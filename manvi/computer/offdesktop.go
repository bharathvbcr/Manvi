package computer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	defaultOffDesktopTimeout      = 5 * time.Second
	maxOffDesktopTimeout          = 60 * time.Second
	defaultOffDesktopMaxRespBytes = 1 << 20 // 1 MiB
)

// OffDesktopPolicy defines the strict sandbox allowlists enforced by the
// deterministic runner when executing schema_version 2 http_request and
// exec_script steps. An empty allowlist denies all executions of that kind.
type OffDesktopPolicy struct {
	AllowedHosts         []string
	AllowedBinaries      []string
	AllowedScriptDigests []string
	AllowedEnv           []string
	MaxTimeout           time.Duration
	MaxResponseBytes     int64
	HTTPClient           *http.Client
}

func (p *OffDesktopPolicy) effectiveMaxTimeout() time.Duration {
	if p == nil || p.MaxTimeout <= 0 || p.MaxTimeout > maxOffDesktopTimeout {
		return maxOffDesktopTimeout
	}
	return p.MaxTimeout
}

func (p *OffDesktopPolicy) effectiveMaxBytes() int64 {
	if p == nil || p.MaxResponseBytes <= 0 || p.MaxResponseBytes > defaultOffDesktopMaxRespBytes {
		return defaultOffDesktopMaxRespBytes
	}
	return p.MaxResponseBytes
}

func (p *OffDesktopPolicy) allowsHost(host string) bool {
	if p == nil || len(p.AllowedHosts) == 0 {
		return false
	}
	host = strings.ToLower(strings.TrimSpace(host))
	for _, allowed := range p.AllowedHosts {
		a := strings.ToLower(strings.TrimSpace(allowed))
		if a == "" {
			continue
		}
		if a == host {
			return true
		}
		// Match host without port if policy specifies bare hostname.
		if !strings.Contains(a, ":") {
			if h, _, ok := strings.Cut(host, ":"); ok && h == a {
				return true
			}
		}
	}
	return false
}

func (p *OffDesktopPolicy) allowsBinary(binary, resolved string) bool {
	if p == nil || len(p.AllowedBinaries) == 0 {
		return false
	}
	for _, allowed := range p.AllowedBinaries {
		a := strings.TrimSpace(allowed)
		if a == "" {
			continue
		}
		if a == binary || (resolved != "" && a == resolved) {
			return true
		}
		if resolved != "" && filepath.Base(resolved) == a && !strings.ContainsAny(a, `/\`) {
			return true
		}
	}
	return false
}

func (p *OffDesktopPolicy) allowsScriptDigest(sum string) bool {
	if p == nil || len(p.AllowedScriptDigests) == 0 {
		return true
	}
	sum = strings.ToLower(strings.TrimSpace(sum))
	for _, allowed := range p.AllowedScriptDigests {
		if strings.EqualFold(strings.TrimSpace(allowed), sum) {
			return true
		}
	}
	return false
}

var (
	tinyPNGOnce   sync.Once
	tinyPNGBase64 string
)

func offDesktopPlaceholderPNG() string {
	tinyPNGOnce.Do(func() {
		img := image.NewRGBA(image.Rect(0, 0, 1, 1))
		img.SetRGBA(0, 0, color.RGBA{0, 0, 0, 0})
		var buf bytes.Buffer
		_ = png.Encode(&buf, img)
		tinyPNGBase64 = base64.StdEncoding.EncodeToString(buf.Bytes())
	})
	return tinyPNGBase64
}

func stepTimeout(specMillis int, policy *OffDesktopPolicy) time.Duration {
	d := defaultOffDesktopTimeout
	if specMillis > 0 {
		d = time.Duration(specMillis) * time.Millisecond
	}
	if maxD := policy.effectiveMaxTimeout(); d > maxD {
		d = maxD
	}
	return d
}

// executeOffDesktopStep runs an http_request or exec_script step within the
// sandbox policy, applying privacy redaction and producing standard Runner
// observation, receipt, and workflow receipt events.
func executeOffDesktopStep(ctx context.Context, opts RunOptions, session Session, outputs map[string]workflow.Value, command workflow.Command) workResult {
	r := workResult{epoch: session.Epoch, command: command}
	if opts.OffDesktop == nil {
		reason := "off-desktop execution policy is not configured"
		r.receipt = &Receipt{ActionID: command.ActionID, Delivery: "not_sent"}
		r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: "not_sent", FailureCode: string(workflow.FailureCheckpoint), Reason: reason}
		return r
	}
	var (
		val     workflow.Value
		rawText string
		err     error
	)
	switch command.Step.Kind {
	case "http_request":
		val, rawText, err = runHTTPRequestStep(ctx, opts.OffDesktop, command.Step, opts.Inputs, outputs, opts.Privacy)
	case "exec_script":
		val, rawText, err = runExecScriptStep(ctx, opts.OffDesktop, command.Step, opts.Inputs, outputs, opts.Privacy)
	default:
		err = fmt.Errorf("unsupported off-desktop step kind %q", command.Step.Kind)
	}
	if err != nil {
		reason := opts.Privacy.Scrub(err.Error())
		r.receipt = &Receipt{ActionID: command.ActionID, Delivery: "not_sent"}
		r.event = workflow.Event{
			Kind:        "receipt",
			ActionID:    command.ActionID,
			Delivery:    "not_sent",
			FailureCode: string(workflow.FailureCheckpoint),
			Reason:      reason,
		}
		return r
	}
	obsID := command.ActionID + ":obs"
	obs := synthesizeOffDesktopObservation(obsID, session, command.Step, val, rawText, opts.Privacy)
	r.observation = &obs
	r.receipt = &Receipt{ActionID: command.ActionID, Delivery: "sent"}
	r.event = workflow.Event{
		Kind:     "receipt",
		ActionID: command.ActionID,
		Delivery: "sent",
		Observation: workflow.Observation{
			ID:       obsID,
			Complete: true,
			Matches:  1,
			TargetID: "offdesktop:" + command.Step.ID,
			Value:    val,
		},
	}
	return r
}

func synthesizeOffDesktopObservation(obsID string, session Session, step workflow.Step, val workflow.Value, rawText string, privacy PrivacyPolicy) Observation {
	nodes := make([]Node, 0, 2)
	if step.Output != "" {
		disp := privacy.Scrub(val.Display())
		nodes = append(nodes, Node{
			ID:      "offdesktop:" + step.ID,
			Role:    "text_field",
			Name:    step.Output,
			Value:   &disp,
			Enabled: true,
		})
	} else if rawText != "" {
		scrubbed := privacy.Scrub(rawText)
		if len(scrubbed) > 1024 {
			scrubbed = scrubbed[:1024]
		}
		nodes = append(nodes, Node{
			ID:      "offdesktop:" + step.ID,
			Role:    "text_field",
			Name:    step.ID,
			Value:   &scrubbed,
			Enabled: true,
		})
	}
	return Observation{
		ID:       obsID,
		Epoch:    session.Epoch,
		Complete: true,
		Window: Window{
			ID:    session.Window.ID,
			PID:   session.Window.PID,
			Title: "off-desktop:" + step.Kind,
		},
		Screenshot: Screenshot{
			MIMEType: "image/png",
			Width:    1,
			Height:   1,
			Base64:   offDesktopPlaceholderPNG(),
		},
		Nodes: nodes,
	}
}

func runHTTPRequestStep(ctx context.Context, policy *OffDesktopPolicy, step workflow.Step, inputs, outputs map[string]workflow.Value, privacy PrivacyPolicy) (workflow.Value, string, error) {
	spec := step.HTTP
	if spec == nil {
		return workflow.Value{}, "", errors.New("http_request step missing http spec")
	}
	u, err := url.Parse(spec.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return workflow.Value{}, "", errors.New("http_request URL is invalid")
	}
	if !policy.allowsHost(u.Host) {
		return workflow.Value{}, "", fmt.Errorf("http_request host %q is not allowlisted", u.Host)
	}
	var bodyReader io.Reader
	if spec.Body != nil {
		v, err := workflow.Resolve(*spec.Body, inputs, outputs)
		if err != nil {
			return workflow.Value{}, "", err
		}
		bodyReader = strings.NewReader(v.Display())
	}
	timeout := stepTimeout(spec.TimeoutMillis, policy)
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(stepCtx, spec.Method, spec.URL, bodyReader)
	if err != nil {
		return workflow.Value{}, "", err
	}
	for k, ref := range spec.Headers {
		v, err := workflow.Resolve(ref, inputs, outputs)
		if err != nil {
			return workflow.Value{}, "", err
		}
		req.Header.Set(k, v.Display())
	}
	client := buildSandboxedHTTPClient(policy, timeout)
	resp, err := client.Do(req)
	if err != nil {
		return workflow.Value{}, "", err
	}
	defer resp.Body.Close()
	maxBytes := policy.effectiveMaxBytes()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return workflow.Value{}, "", err
	}
	if int64(len(rawBody)) > maxBytes {
		return workflow.Value{}, "", errors.New("http_request response exceeded maximum size")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(rawBody))
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return workflow.Value{}, "", fmt.Errorf("http_request returned status %d: %s", resp.StatusCode, privacy.Scrub(snippet))
	}
	return parseOffDesktopOutput(step, spec.ExtractPath, string(rawBody), privacy)
}

func buildSandboxedHTTPClient(policy *OffDesktopPolicy, timeout time.Duration) *http.Client {
	base := policy.HTTPClient
	var transport http.RoundTripper
	if base != nil {
		transport = base.Transport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("http_request exceeded redirect limit")
			}
			if !policy.allowsHost(req.URL.Host) {
				return fmt.Errorf("http_request redirect host %q is not allowlisted", req.URL.Host)
			}
			return nil
		},
	}
}

func runExecScriptStep(ctx context.Context, policy *OffDesktopPolicy, step workflow.Step, inputs, outputs map[string]workflow.Value, privacy PrivacyPolicy) (workflow.Value, string, error) {
	spec := step.Script
	if spec == nil {
		return workflow.Value{}, "", errors.New("exec_script step missing script spec")
	}
	resolved, err := exec.LookPath(spec.Binary)
	if err != nil {
		return workflow.Value{}, "", fmt.Errorf("exec_script binary %q not found: %w", spec.Binary, err)
	}
	if !policy.allowsBinary(spec.Binary, resolved) {
		return workflow.Value{}, "", fmt.Errorf("exec_script binary %q is not allowlisted", spec.Binary)
	}
	if spec.SHA256 != "" || len(policy.AllowedScriptDigests) > 0 {
		sum, err := fileSHA256(resolved)
		if err != nil {
			return workflow.Value{}, "", fmt.Errorf("exec_script digest check: %w", err)
		}
		if spec.SHA256 != "" && !strings.EqualFold(sum, spec.SHA256) {
			return workflow.Value{}, "", errors.New("exec_script binary sha256 mismatch")
		}
		if !policy.allowsScriptDigest(sum) {
			return workflow.Value{}, "", errors.New("exec_script binary sha256 is not allowlisted")
		}
	}
	args := make([]string, 0, len(spec.Args))
	for _, ref := range spec.Args {
		v, err := workflow.Resolve(ref, inputs, outputs)
		if err != nil {
			return workflow.Value{}, "", err
		}
		args = append(args, v.Display())
	}
	timeout := stepTimeout(spec.TimeoutMillis, policy)
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(stepCtx, resolved, args...)
	cmd.Env = offDesktopChildEnv(policy)
	cmd.WaitDelay = 2 * time.Second
	maxBytes := policy.effectiveMaxBytes()
	var stdout, stderr limitedBuffer
	stdout.limit = maxBytes
	stderr.limit = 64 << 10
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText == "" {
			errText = err.Error()
		}
		return workflow.Value{}, "", fmt.Errorf("exec_script failed: %s", privacy.Scrub(errText))
	}
	return parseOffDesktopOutput(step, spec.ExtractPath, strings.TrimSpace(stdout.String()), privacy)
}

var baseOffDesktopEnvAllowlist = []string{"PATH", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "TZ"}

func offDesktopChildEnv(policy *OffDesktopPolicy) []string {
	allow := append([]string(nil), baseOffDesktopEnvAllowlist...)
	if policy != nil {
		for _, name := range policy.AllowedEnv {
			if !slices.Contains(allow, name) {
				allow = append(allow, name)
			}
		}
	}
	raw := make([]string, 0, len(allow))
	for _, name := range allow {
		if val, ok := os.LookupEnv(name); ok {
			raw = append(raw, name+"="+val)
		}
	}
	return childenv.WithoutProviderCredentials(raw)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type limitedBuffer struct {
	bytes.Buffer
	limit int64
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if int64(b.Len()+len(p)) > b.limit {
		return 0, errors.New("output exceeds size limit")
	}
	return b.Buffer.Write(p)
}

func parseOffDesktopOutput(step workflow.Step, extractPath, raw string, privacy PrivacyPolicy) (workflow.Value, string, error) {
	text := raw
	if extractPath != "" {
		extracted, err := extractJSONPath(raw, extractPath)
		if err != nil {
			return workflow.Value{}, "", err
		}
		text = extracted
	}
	if step.Output == "" {
		return workflow.Value{Type: "string", Text: privacy.Scrub(text)}, text, nil
	}
	if step.OutputType == "string" {
		text = privacy.Scrub(text)
	}
	val, err := ParseValue(text, step.OutputType, step.Currency)
	if err != nil {
		return workflow.Value{}, "", err
	}
	return val, text, nil
}

func extractJSONPath(raw, path string) (string, error) {
	var cur any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&cur); err != nil {
		return "", fmt.Errorf("extract_path requires JSON payload: %w", err)
	}
	for _, segment := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", fmt.Errorf("extract_path segment %q not found", segment)
		}
		next, exists := m[segment]
		if !exists {
			return "", fmt.Errorf("extract_path segment %q missing", segment)
		}
		cur = next
	}
	switch v := cur.(type) {
	case string:
		return v, nil
	case json.Number:
		return v.String(), nil
	case bool:
		return strconv.FormatBool(v), nil
	case nil:
		return "", errors.New("extract_path resolved to null")
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

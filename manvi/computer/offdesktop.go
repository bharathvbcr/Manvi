package computer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	AllowedHosts []string
	// AllowedBinaries are absolute paths. A step names one by path or by name.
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

// program is the listed file that a step means by binary: the path itself, or
// the name of a listed file. PATH is not searched, so what runs is what the host
// listed, wherever the process was started from.
func (p *OffDesktopPolicy) program(binary string) (string, bool) {
	if p == nil {
		return "", false
	}
	for _, allowed := range p.AllowedBinaries {
		if !filepath.IsAbs(allowed) {
			continue
		}
		name := filepath.Base(allowed)
		if binary == allowed || binary == name || binary+".exe" == name {
			return allowed, true
		}
	}
	return "", false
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

// headlessDesktop stands in when a program has no interface steps. There is no
// window to stop, so a pause or resume only moves the epoch, and nothing can be
// done to it.
type headlessDesktop struct{}

var errHeadless = errors.New("this run has no desktop")

// headlessSurface names what a headless run is about, for its records.
func headlessSurface(s Session) Surface {
	return ScriptContextSurface("off_desktop", s.ID, "off-desktop run")
}

func (headlessDesktop) Observe(_ context.Context, s Session) (Observation, error) {
	return Observation{
		ID: fmt.Sprintf("%s:epoch-%d", s.ID, s.Epoch), Epoch: s.Epoch, Complete: true,
		CapturedAtMillis: uint64(time.Now().UnixMilli()), Surface: headlessSurface(s),
	}, nil
}
func (headlessDesktop) Resolve(context.Context, Session, string, Selector) (Node, error) {
	return Node{}, errHeadless
}
func (headlessDesktop) Act(context.Context, Session, Action) (Receipt, error) {
	return Receipt{}, errHeadless
}
func (headlessDesktop) Approve(context.Context, Session, Action) (string, error) {
	return "", errHeadless
}
func (headlessDesktop) HumanAct(context.Context, Session, Action) (Receipt, error) {
	return Receipt{}, errHeadless
}
func (headlessDesktop) Control(_ context.Context, s Session, _ string) (Session, error) {
	s.Epoch++
	return s, nil
}
func (headlessDesktop) Resume(_ context.Context, s Session, _ string) (Session, error) {
	s.Epoch++
	return s, nil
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
	if !opts.Mode.AllowsInput() {
		if err := opts.OnRecord(Record{Kind: "planned_action", Stage: string(opts.Mode), StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "planner", Epoch: session.Epoch, Reason: fmt.Sprintf("mode %s sends no requests and runs no programs", opts.Mode)}); err != nil {
			r.err = err
			return r
		}
		delivery, code, reason := "dry_run", "", ""
		if command.Step.Output != "" {
			delivery, code = "not_sent", string(workflow.FailurePolicyDenied)
			reason = fmt.Sprintf("mode %s does not run the step, so output %q is unknown", opts.Mode, command.Step.Output)
		}
		r.receipt = &Receipt{ActionID: command.ActionID, Delivery: delivery}
		r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: delivery, FailureCode: code, Reason: reason}
		return r
	}
	var (
		val     workflow.Value
		rawText string
		err     error
		// started: the request may have reached the server, or the program ran.
		started bool
	)
	switch command.Step.Kind {
	case "http_request":
		val, rawText, started, err = runHTTPRequestStep(ctx, opts.OffDesktop, command.Step, opts.Inputs, outputs, opts.Privacy)
	case "exec_script":
		val, rawText, started, err = runExecScriptStep(ctx, opts.OffDesktop, command.Step, opts.Inputs, outputs, opts.Privacy)
	default:
		err = fmt.Errorf("unsupported off-desktop step kind %q", command.Step.Kind)
	}
	if err != nil {
		reason := opts.Privacy.Scrub(err.Error())
		delivery := "not_sent"
		if started && command.Step.Effect == "change" {
			// It may have changed something before it failed: nothing may take this
			// for a step that can simply be done again.
			delivery = "unknown"
		}
		r.receipt = &Receipt{ActionID: command.ActionID, Delivery: delivery}
		r.event = workflow.Event{
			Kind:        "receipt",
			ActionID:    command.ActionID,
			Delivery:    delivery,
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
		ID:               obsID,
		Epoch:            session.Epoch,
		Complete:         true,
		Surface:          ScriptContextSurface("off_desktop", session.ID+":"+step.ID, "off-desktop:"+step.Kind),
		CapturedAtMillis: uint64(time.Now().UnixMilli()),
		Nodes:            nodes,
	}
}

func runHTTPRequestStep(ctx context.Context, policy *OffDesktopPolicy, step workflow.Step, inputs, outputs map[string]workflow.Value, privacy PrivacyPolicy) (workflow.Value, string, bool, error) {
	spec := step.HTTP
	if spec == nil {
		return workflow.Value{}, "", false, errors.New("http_request step missing http spec")
	}
	u, err := url.Parse(spec.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return workflow.Value{}, "", false, errors.New("http_request URL is invalid")
	}
	if !policy.allowsHost(u.Host) {
		return workflow.Value{}, "", false, fmt.Errorf("http_request host %q is not allowlisted", u.Host)
	}
	var bodyReader io.Reader
	if spec.Body != nil {
		v, err := workflow.Resolve(*spec.Body, inputs, outputs)
		if err != nil {
			return workflow.Value{}, "", false, err
		}
		if v.Type == "file" {
			content, _, err := v.File.DecodeBytes()
			if err != nil {
				return workflow.Value{}, "", false, err
			}
			bodyReader = bytes.NewReader(content)
		} else {
			bodyReader = strings.NewReader(v.Display())
		}
	}
	timeout := stepTimeout(spec.TimeoutMillis, policy)
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(stepCtx, spec.Method, spec.URL, bodyReader)
	if err != nil {
		return workflow.Value{}, "", false, err
	}
	for k, ref := range spec.Headers {
		v, err := workflow.Resolve(ref, inputs, outputs)
		if err != nil {
			return workflow.Value{}, "", false, err
		}
		req.Header.Set(k, v.Display())
	}
	client := buildSandboxedHTTPClient(policy, timeout)
	resp, err := client.Do(req)
	if err != nil {
		var dial *net.OpError
		notConnected := errors.As(err, &dial) && dial.Op == "dial"
		return workflow.Value{}, "", !notConnected, err
	}
	defer func() { _ = resp.Body.Close() }()
	maxBytes := policy.effectiveMaxBytes()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return workflow.Value{}, "", true, err
	}
	if int64(len(rawBody)) > maxBytes {
		return workflow.Value{}, "", true, errors.New("http_request response exceeded maximum size")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(rawBody))
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return workflow.Value{}, "", true, fmt.Errorf("http_request returned status %d: %s", resp.StatusCode, privacy.Scrub(snippet))
	}
	val, text, err := parseOffDesktopOutput(step, spec.ExtractPath, string(rawBody), privacy)
	return val, text, true, err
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
			if req.URL.Scheme != "https" && (req.URL.Scheme != "http" || via[len(via)-1].URL.Scheme == "https") {
				return errors.New("http_request redirect leaves https")
			}
			if !policy.allowsHost(req.URL.Host) {
				return fmt.Errorf("http_request redirect host %q is not allowlisted", req.URL.Host)
			}
			return nil
		},
	}
}

func runExecScriptStep(ctx context.Context, policy *OffDesktopPolicy, step workflow.Step, inputs, outputs map[string]workflow.Value, privacy PrivacyPolicy) (workflow.Value, string, bool, error) {
	spec := step.Exec
	if spec == nil {
		return workflow.Value{}, "", false, errors.New("exec_script step missing exec spec")
	}
	resolved, ok := policy.program(spec.Binary)
	if !ok {
		return workflow.Value{}, "", false, fmt.Errorf("exec_script binary %q is not allowlisted", spec.Binary)
	}
	if spec.SHA256 != "" || len(policy.AllowedScriptDigests) > 0 {
		sum, err := fileSHA256(resolved)
		if err != nil {
			return workflow.Value{}, "", false, fmt.Errorf("exec_script digest check: %w", err)
		}
		if spec.SHA256 != "" && !strings.EqualFold(sum, spec.SHA256) {
			return workflow.Value{}, "", false, errors.New("exec_script binary sha256 mismatch")
		}
		if !policy.allowsScriptDigest(sum) {
			return workflow.Value{}, "", false, errors.New("exec_script binary sha256 is not allowlisted")
		}
	}
	args := make([]string, 0, len(spec.Args))
	for _, ref := range spec.Args {
		v, err := workflow.Resolve(ref, inputs, outputs)
		if err != nil {
			return workflow.Value{}, "", false, err
		}
		args = append(args, v.Display())
	}
	timeout := stepTimeout(spec.TimeoutMillis, policy)
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := runHostProcess(stepCtx, "", offDesktopChildEnv(policy), int(policy.effectiveMaxBytes()), append([]string{resolved}, args...))
	if out.err != nil {
		errText := out.err.Error()
		if text := strings.TrimSpace(string(out.stderr)); text != "" && stepCtx.Err() == nil {
			errText = text
		}
		var never *exec.Error
		return workflow.Value{}, "", !errors.As(out.err, &never), fmt.Errorf("exec_script failed: %s", privacy.Scrub(errText))
	}
	if out.stdoutCut {
		return workflow.Value{}, "", true, errors.New("exec_script output exceeded maximum size")
	}
	val, text, err := parseOffDesktopOutput(step, spec.ExtractPath, strings.TrimSpace(string(out.stdout)), privacy)
	return val, text, true, err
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
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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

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
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// exec_script steps. An empty AllowedHosts denies every http_request, and an
// empty AllowedBinaries every exec_script.
type OffDesktopPolicy struct {
	// AllowedHosts names hosts. An entry without a port admits every port.
	AllowedHosts []string
	// AllowedBinaries are absolute paths, and any other entry admits nothing. A step
	// names one by its path or by its last element. PATH is not searched.
	AllowedBinaries []string
	// AllowedScriptDigests narrows AllowedBinaries to programs with one of these
	// SHA-256 digests. Empty adds no such limit.
	AllowedScriptDigests []string
	// AllowedEnv is added to the few names a program always gets.
	AllowedEnv       []string
	MaxTimeout       time.Duration
	MaxResponseBytes int64
	HTTPClient       *http.Client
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

func (p *OffDesktopPolicy) allowsURL(u *url.URL) bool {
	if p == nil {
		return false
	}
	host, port := normalHost(u.Hostname()), u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	if host == "" {
		return false
	}
	for _, entry := range p.AllowedHosts {
		entry = strings.TrimSpace(entry)
		wantHost, wantPort, err := net.SplitHostPort(entry)
		if err != nil {
			wantHost, wantPort = strings.Trim(entry, "[]"), ""
		}
		if normalHost(wantHost) == host && (wantPort == "" || wantPort == port) {
			return true
		}
	}
	return false
}

// permits checks a step against the host and binary allowlists. It sends and
// starts nothing.
func (p *OffDesktopPolicy) permits(step workflow.Step) error {
	switch {
	case p == nil:
		return errors.New("off-desktop execution policy is not configured")
	case step.HTTP != nil:
		u, err := url.Parse(step.HTTP.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return errors.New("http_request URL is invalid")
		}
		if !p.allowsURL(u) {
			return fmt.Errorf("http_request host %q is not allowlisted", u.Host)
		}
	case step.Script != nil:
		if _, ok := p.program(step.Script.Binary); !ok {
			return fmt.Errorf("exec_script binary %q is not allowlisted", step.Script.Binary)
		}
	default:
		return fmt.Errorf("unsupported off-desktop step kind %q", step.Kind)
	}
	return nil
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

func normalHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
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
//
// The receipt's delivery says what is known about the effect, because a caller
// that reads "not_sent" may do the same thing another way:
//
//	sent      the step ran and succeeded
//	not_sent  it was refused or stopped before anything left this process
//	failed    a read ran and did not succeed
//	unknown   a change was sent and its outcome is not known to be success
func executeOffDesktopStep(ctx context.Context, opts RunOptions, session Session, outputs map[string]workflow.Value, command workflow.Command) workResult {
	r := workResult{epoch: session.Epoch, command: command}
	refused := func(delivery, reason string) workResult {
		r.receipt = &Receipt{ActionID: command.ActionID, Delivery: delivery}
		r.event = workflow.Event{
			Kind:        "receipt",
			ActionID:    command.ActionID,
			Delivery:    delivery,
			FailureCode: string(workflow.FailureCheckpoint),
			Reason:      opts.Privacy.Scrub(reason),
		}
		return r
	}
	if opts.OffDesktop == nil {
		return refused("not_sent", "off-desktop execution policy is not configured")
	}
	if modeHoldsHostStep(opts.Mode) {
		// The policy is still asked, so a preview shows a step it would refuse.
		if err := opts.OffDesktop.permits(command.Step); err != nil {
			return refused("not_sent", err.Error())
		}
		return planHostStep(opts, session, command)
	}
	started := time.Now()
	var (
		val        workflow.Value
		rawText    string
		dispatched bool
		err        error
	)
	switch command.Step.Kind {
	case "http_request":
		val, rawText, dispatched, err = runHTTPRequestStep(ctx, opts.OffDesktop, command.Step, opts.Inputs, outputs, opts.Privacy)
	case "exec_script":
		val, rawText, dispatched, err = runExecScriptStep(ctx, opts.OffDesktop, command.Step, opts.Inputs, outputs, opts.Privacy)
	default:
		err = fmt.Errorf("unsupported off-desktop step kind %q", command.Step.Kind)
	}
	if err != nil {
		r := refused(failedDelivery(command.Step, dispatched), err.Error())
		if dispatched {
			r.receipt.Timings = dispatchTimings(started)
			r.event.Timings = eventTimingsFromReceipt(r.receipt)
		}
		return r
	}
	obsID := command.ActionID + ":obs"
	obs := synthesizeOffDesktopObservation(obsID, session, command.Step, val, rawText, opts.Privacy)
	r.observation = &obs
	r.receipt = &Receipt{ActionID: command.ActionID, Delivery: "sent", Timings: dispatchTimings(started)}
	r.event = workflow.Event{
		Timings:  eventTimingsFromReceipt(r.receipt),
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

// planHostStep records a step that no broker serves as planned, and runs
// nothing. The reducer decides whether the plan can go on without its result.
func planHostStep(opts RunOptions, session Session, command workflow.Command) workResult {
	r := workResult{epoch: session.Epoch, command: command}
	reason := fmt.Sprintf("mode %s planned %s without running it", opts.Mode, command.Step.Kind)
	if err := opts.OnRecord(Record{Kind: "planned_action", Stage: string(opts.Mode), StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "planner", Epoch: session.Epoch, Reason: reason}); err != nil {
		r.err = err
		return r
	}
	r.receipt = &Receipt{ActionID: command.ActionID, Delivery: "dry_run"}
	r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: "dry_run", Reason: reason}
	return r
}

// dispatchTimings is how long the step's own request or program took.
func dispatchTimings(started time.Time) *ReceiptTimings {
	ms := elapsedUint64Millis(started)
	return &ReceiptTimings{DispatchMillis: &ms}
}

// failedDelivery is the disposition of an off-desktop or script step that did
// not succeed.
func failedDelivery(step workflow.Step, dispatched bool) string {
	switch {
	case !dispatched:
		return "not_sent"
	case !step.MayChange():
		return "failed"
	}
	return "unknown"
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
		scrubbed := snippet(privacy.Scrub(rawText), 1024)
		nodes = append(nodes, Node{
			ID:      "offdesktop:" + step.ID,
			Role:    "text_field",
			Name:    step.ID,
			Value:   &scrubbed,
			Enabled: true,
		})
	}
	// The surface keeps the session's identity without its geometry: there is no
	// frame to place anything in.
	title := "off-desktop:" + step.Kind
	surface := session.EffectiveSurface().Clone()
	if surface.Kind == "" || surface.Kind == SurfaceOSWindow {
		surface = OSWindowSurface(Window{ID: surface.WindowID, PID: surface.PID, Title: title})
	}
	surface.Title = title
	return Observation{
		ID:       obsID,
		Epoch:    session.Epoch,
		Complete: true,
		Surface:  surface,
		Screenshot: &Screenshot{
			MIMEType: "image/png",
			Width:    1,
			Height:   1,
			Base64:   offDesktopPlaceholderPNG(),
		},
		Nodes: nodes,
	}
}

// runHTTPRequestStep also reports whether the request may have reached the
// server.
func runHTTPRequestStep(ctx context.Context, policy *OffDesktopPolicy, step workflow.Step, inputs, outputs map[string]workflow.Value, privacy PrivacyPolicy) (val workflow.Value, text string, dispatched bool, err error) {
	refuse := func(err error) (workflow.Value, string, bool, error) {
		return workflow.Value{}, "", dispatched, err
	}
	spec := step.HTTP
	if spec == nil {
		return refuse(errors.New("http_request step missing http spec"))
	}
	if err := policy.permits(step); err != nil {
		return refuse(err)
	}
	var bodyReader io.Reader
	if spec.Body != nil {
		v, err := workflow.Resolve(*spec.Body, inputs, outputs)
		if err != nil {
			return refuse(err)
		}
		if v.Type == "file" {
			content, _, err := v.File.DecodeBytes()
			if err != nil {
				return refuse(err)
			}
			bodyReader = bytes.NewReader(content)
		} else {
			bodyReader = strings.NewReader(v.Display())
		}
	}
	timeout := stepTimeout(spec.TimeoutMillis, policy)
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// A request is known not to have left only when a connection was asked for
	// and none was had. A transport that reports neither leaves that unknown.
	var asked, connected atomic.Bool
	stepCtx = httptrace.WithClientTrace(stepCtx, &httptrace.ClientTrace{
		GetConn: func(string) { asked.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	req, err := http.NewRequestWithContext(stepCtx, spec.Method, spec.URL, bodyReader)
	if err != nil {
		return refuse(err)
	}
	for k, ref := range spec.Headers {
		v, err := workflow.Resolve(ref, inputs, outputs)
		if err != nil {
			return refuse(err)
		}
		if strings.ContainsAny(v.Display(), "\r\n\x00") {
			return refuse(fmt.Errorf("http_request header %q has a line break in its value", k))
		}
		req.Header.Set(k, v.Display())
	}
	client := buildSandboxedHTTPClient(policy, step, timeout)
	resp, err := client.Do(req)
	dispatched = connected.Load() || !asked.Load()
	if err != nil {
		return refuse(err)
	}
	defer func() { _ = resp.Body.Close() }()
	maxBytes := policy.effectiveMaxBytes()
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return refuse(err)
	}
	if int64(len(rawBody)) > maxBytes {
		return refuse(errors.New("http_request response exceeded maximum size"))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return refuse(fmt.Errorf("http_request returned status %d: %s", resp.StatusCode, snippet(privacy.Scrub(strings.TrimSpace(string(rawBody))), 256)))
	}
	val, text, err = parseOffDesktopOutput(step, spec.ExtractPath, string(rawBody), privacy)
	return val, text, dispatched, err
}

// buildSandboxedHTTPClient follows redirects for a read only: a person approved a
// change for its own URL and no other. What the artifact put in the request, which
// may be a credential under any name, stays with the origin it was written for.
func buildSandboxedHTTPClient(policy *OffDesktopPolicy, step workflow.Step, timeout time.Duration) *http.Client {
	base := policy.HTTPClient
	var transport http.RoundTripper
	if base != nil {
		transport = base.Transport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if step.MayChange() {
				return errors.New("http_request with a change effect was redirected, and a redirect is not what was approved")
			}
			if len(via) >= 5 {
				return errors.New("http_request exceeded redirect limit")
			}
			if (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.User != nil {
				return errors.New("http_request redirect URL is invalid")
			}
			if req.URL.Scheme == "http" && via[len(via)-1].URL.Scheme == "https" {
				return errors.New("http_request redirect from https to http is refused")
			}
			if !policy.allowsURL(req.URL) {
				return fmt.Errorf("http_request redirect host %q is not allowlisted", req.URL.Host)
			}
			if !sameOrigin(req.URL, via[0].URL) {
				if req.Body != nil && req.Body != http.NoBody {
					return errors.New("http_request redirect would send the request body to another origin")
				}
				// Each hop starts from the first request's headers, so a chain that
				// comes back to the first origin has them again.
				for name := range step.HTTP.Headers {
					req.Header.Del(name)
				}
				req.Header.Del("Referer")
			}
			return nil
		},
	}
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "http" {
			return "80"
		}
		return "443"
	}
	return a.Scheme == b.Scheme && normalHost(a.Hostname()) == normalHost(b.Hostname()) && port(a) == port(b)
}

// runExecScriptStep also reports whether the program was started.
func runExecScriptStep(ctx context.Context, policy *OffDesktopPolicy, step workflow.Step, inputs, outputs map[string]workflow.Value, privacy PrivacyPolicy) (val workflow.Value, text string, dispatched bool, err error) {
	refuse := func(err error) (workflow.Value, string, bool, error) {
		return workflow.Value{}, "", dispatched, err
	}
	spec := step.Script
	if spec == nil {
		return refuse(errors.New("exec_script step missing script spec"))
	}
	if err := policy.permits(step); err != nil {
		return refuse(err)
	}
	resolved, ok := policy.program(spec.Binary)
	if !ok {
		return refuse(fmt.Errorf("exec_script binary %q is not allowlisted", spec.Binary))
	}
	if spec.SHA256 != "" || len(policy.AllowedScriptDigests) > 0 {
		sum, err := fileSHA256(resolved)
		if err != nil {
			return refuse(fmt.Errorf("exec_script digest check: %w", err))
		}
		if spec.SHA256 != "" && !strings.EqualFold(sum, spec.SHA256) {
			return refuse(errors.New("exec_script binary sha256 mismatch"))
		}
		if !policy.allowsScriptDigest(sum) {
			return refuse(errors.New("exec_script binary sha256 is not allowlisted"))
		}
	}
	args := make([]string, 0, len(spec.Args))
	for _, ref := range spec.Args {
		v, err := workflow.Resolve(ref, inputs, outputs)
		if err != nil {
			return refuse(err)
		}
		args = append(args, v.Display())
	}
	// A person approved the step (workflow.Step.MayChange). What run_command
	// refuses even then, this refuses too, on the arguments as they resolved.
	argv := append([]string{spec.Binary}, args...)
	line := workflow.ShellLine(argv)
	if status, reason, _ := scanScriptSecrets(line, ""); status != "clean" {
		return refuse(fmt.Errorf("exec_script refused: %s", reason))
	}
	if _, reason, denied := stage1HardDeny(workflow.Step{Kind: "run_command"}, spec.Binary, line); denied {
		return refuse(fmt.Errorf("exec_script refused: %s", reason))
	}
	timeout := stepTimeout(spec.TimeoutMillis, policy)
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	child, err := hostChild{
		path: resolved, name: spec.Binary, args: args,
		env:         childenv.Allowlisted(append(append([]string(nil), baseOffDesktopEnvAllowlist...), policy.AllowedEnv...)),
		stdoutLimit: int(policy.effectiveMaxBytes()), stderrLimit: 64 << 10,
	}.run(stepCtx)
	dispatched = child.started
	if err != nil {
		reason := err.Error()
		if errText := strings.TrimSpace(privacy.scrubCut(string(child.stderr))); errText != "" {
			reason += ": " + snippet(errText, 1024)
		}
		return refuse(fmt.Errorf("exec_script failed: %s", reason))
	}
	if child.stdoutCut {
		return refuse(errors.New("exec_script output exceeds size limit"))
	}
	val, text, err = parseOffDesktopOutput(step, spec.ExtractPath, strings.TrimSpace(string(child.stdout)), privacy)
	return val, text, dispatched, err
}

// baseOffDesktopEnvAllowlist is what an exec_script program gets besides
// OffDesktopPolicy.AllowedEnv.
var baseOffDesktopEnvAllowlist = []string{"PATH", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "TZ"}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the path a binary the host allowlisted resolved to, read only to hash it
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
	// Scrubbed whatever its type is to be, as a value read from the screen is:
	// a number that carries a watched secret must not leave as a number.
	text = privacy.Scrub(text)
	if step.Output == "" {
		return workflow.Value{Type: "string", Text: snippet(text, 1024)}, text, nil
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
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("extract_path requires a single JSON payload")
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

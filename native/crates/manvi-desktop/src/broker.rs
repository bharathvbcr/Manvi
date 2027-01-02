#![forbid(unsafe_code)]

use crate::platform::{SupervisedChild, inherit_lease, terminate, watch_parent};
use crate::region_delta::{CAPABILITY_SCREEN_DELTA, RegionDelta};
use desktop_core::err as error;
use desktop_core::ocr::{accessibility_nodes, click_target};
use desktop_core::{
    AXEvent, AXEventKind, AXWatcherFrame, Action, Attach, Bounds, BrokerEvent, Delivery,
    DesktopError, Effect, InputStamp, MAX_PUSH_OBSERVATION_BYTES, MAX_REQUEST_BYTES,
    MAX_RESPONSE_BYTES, MAX_WORKER_REQUEST_BYTES, OCR_TEXT_SOURCE, Observation, ObservationEvent,
    ObservationMode, OverlayCommand, OverlayVerb, PreviousObservation, Receipt, Request,
    ResolvedTarget, Response, Result, SandboxManifest, Selector, SessionMode, Surface,
    VisualAnchor, VisualMatch, Window, WorkerRequest, elapsed_ms, is_guide_op, now_ms, resolve,
    resolve_script_invocation, resolve_visual, state_fingerprint,
};
use serde::de::DeserializeOwned;
use serde_json::{Value, json};
use std::{
    collections::{HashMap, HashSet, VecDeque},
    io::{self, BufRead, BufReader, Write},
    process::{ChildStdin, Command, Stdio},
    sync::{Arc, Mutex, mpsc},
    thread,
    time::{Duration, Instant},
};

const HELPER_TIMEOUT: Duration = Duration::from_secs(12);
const OBSERVATION_TTL_MS: u64 = 120_000;
const MAX_SESSIONS: usize = 16;
const MAX_HELPERS: usize = 4;
const AX_QUIET_WINDOW: Duration = Duration::from_millis(50);
const AX_SHEET_GRACE_WINDOW: Duration = Duration::from_millis(250);
const AX_MAX_WAIT: Duration = Duration::from_millis(350);
/// How long the broker waits for an AX watcher helper's startup handshake.
const AX_WATCHER_READY_TIMEOUT: Duration = Duration::from_secs(3);
/// Maximum buffered AX events per session before dropping the oldest unread event.
const AX_EVENT_QUEUE_CAP: usize = 64;
const AX_PUSH_QUEUE_CAPACITY: usize = 2;

/// One helper process that answers requests one after another. A driver thread
/// owns both pipes: it writes a request, reads the one reply, and stops after
/// the first transport failure, so a reply can never be paired with a later
/// request. Dropping this kills and reaps the process.
struct SessionWorker {
    req_tx: mpsc::SyncSender<(String, Vec<u8>)>,
    child: SupervisedChild,
    idle_since: Instant,
}

impl SessionWorker {
    fn spawn(
        command: Command,
        tx: mpsc::SyncSender<Event>,
        lease: Option<&std::fs::File>,
    ) -> Result<Self> {
        Self::spawn_inner(command, tx, lease, None, false)
    }

    fn spawn_ax_capture(
        command: Command,
        tx: mpsc::SyncSender<Event>,
        lease: Option<&std::fs::File>,
    ) -> Result<Self> {
        Self::spawn_inner(command, tx, lease, None, true)
    }

    fn spawn_inner(
        mut command: Command,
        tx: mpsc::SyncSender<Event>,
        lease: Option<&std::fs::File>,
        ready_sentinel: Option<&'static str>,
        ax_capture: bool,
    ) -> Result<Self> {
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null());
        inherit_lease(&mut command, lease);
        let mut child = SupervisedChild::new(
            command
                .spawn()
                .map_err(|e| DesktopError::new("helper_start", e.to_string()))?,
        )?;
        let stdin = child
            .stdin
            .take()
            .ok_or_else(|| error("helper_start", "Missing helper input pipe"))?;
        let stdout = child
            .stdout
            .take()
            .ok_or_else(|| error("helper_start", "Missing helper output pipe"))?;
        let (req_tx, req_rx) = mpsc::sync_channel::<(String, Vec<u8>)>(1);
        thread::spawn(move || {
            let mut writer = stdin;
            let mut reader = BufReader::new(stdout);
            if let Some(sentinel) = ready_sentinel {
                while let Ok(Some(line)) = read_bounded(&mut reader, MAX_RESPONSE_BYTES) {
                    if std::str::from_utf8(&line).map(str::trim) == Ok(sentinel) {
                        break;
                    }
                }
            }
            while let Ok((id, bytes)) = req_rx.recv() {
                let result = (|| -> Result<Value> {
                    writer
                        .write_all(&bytes)
                        .and_then(|()| writer.flush())
                        .map_err(|e| DesktopError::new("helper_transport", e.to_string()))?;
                    let resp_bytes = read_bounded(&mut reader, MAX_RESPONSE_BYTES)
                        .map_err(|e| DesktopError::new("helper_transport", e.to_string()))?
                        .ok_or_else(|| {
                            error("helper_exit", "Native helper exited without a response")
                        })?;
                    let response: Response = serde_json::from_slice(&resp_bytes)
                        .map_err(|e| DesktopError::new("helper_protocol", e.to_string()))?;
                    if response.ok {
                        response
                            .result
                            .ok_or_else(|| error("helper_protocol", "Missing helper result"))
                    } else {
                        Err(response
                            .error
                            .unwrap_or_else(|| error("helper_protocol", "Missing helper error")))
                    }
                })();
                let broken = matches!(&result, Err(e) if e.code.starts_with("helper_"));
                let event = if ax_capture {
                    Event::AxCaptureDone(id, result)
                } else {
                    Event::Done(id, result)
                };
                if tx.send(event).is_err() || broken {
                    break;
                }
            }
        });
        Ok(Self {
            req_tx,
            child,
            idle_since: Instant::now(),
        })
    }

    fn is_alive(&mut self) -> bool {
        matches!(self.child.try_wait(), Ok(None))
    }

    fn send(&mut self, id: String, bytes: Vec<u8>) -> Result<()> {
        self.req_tx
            .send((id, bytes))
            .map_err(|_| error("helper_exit", "Native helper driver stopped"))
    }
}

/// How long the broker waits for its overlay helper, during which it answers
/// nobody. Drawing a frame takes a few milliseconds.
const OVERLAY_TIMEOUT: Duration = Duration::from_secs(2);

/// The helper that draws the highlight of a guide session. It ends with this
/// value, and the window system removes the highlight with it.
struct OverlayProcess {
    worker: SessionWorker,
    replies: mpsc::Receiver<Event>,
}

impl OverlayProcess {
    fn start() -> Result<Self> {
        let exe = std::env::current_exe()
            .map_err(|e| DesktopError::new("helper_start", e.to_string()))?;
        let mut command = Command::new(exe);
        command
            .arg("overlay-worker")
            .arg(std::process::id().to_string());
        Self::spawn(command)
    }

    fn spawn(command: Command) -> Result<Self> {
        let (tx, replies) = mpsc::sync_channel(1);
        Ok(Self {
            worker: SessionWorker::spawn(command, tx, None)?,
            replies,
        })
    }

    /// After an error the helper must be dropped: its answer may still come.
    fn send(&mut self, command: &OverlayCommand, timeout: Duration) -> Result<Value> {
        let mut bytes = serde_json::to_vec(command)
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
        bytes.push(b'\n');
        self.worker.send("overlay".into(), bytes)?;
        match self.replies.recv_timeout(timeout) {
            Ok(Event::Done(_, result)) => result,
            Ok(_) => Err(error("helper_protocol", "Unexpected overlay answer")),
            Err(mpsc::RecvTimeoutError::Timeout) => {
                Err(error("helper_timeout", "Overlay helper did not answer"))
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                Err(error("helper_exit", "Overlay helper stopped"))
            }
        }
    }
}

/// Coalesces rapid native AX notifications into one debounced capture trigger:
/// - 50ms quiet window for regular notifications,
/// - 250ms grace window when a sheet or window creation notification is seen,
/// - 350ms maximum wait cap from the first notification in the burst.
#[derive(Debug, Default)]
struct AxDebounceState {
    first_event_at: Option<Instant>,
    last_event_at: Option<Instant>,
    sheet_or_window: bool,
}

impl AxDebounceState {
    fn record(&mut self, kind: AXEventKind, now: Instant) {
        if self.first_event_at.is_none() {
            self.first_event_at = Some(now);
        }
        self.last_event_at = Some(now);
        if kind.is_sheet_or_window() {
            self.sheet_or_window = true;
        }
    }

    fn deadline(&self) -> Option<Instant> {
        let first = self.first_event_at?;
        let last = self.last_event_at?;
        let quiet = if self.sheet_or_window {
            AX_SHEET_GRACE_WINDOW
        } else {
            AX_QUIET_WINDOW
        };
        let quiet_deadline = last + quiet;
        let max_deadline = first + AX_MAX_WAIT;
        Some(quiet_deadline.min(max_deadline))
    }

    fn take_ready(&mut self, now: Instant) -> bool {
        if self.deadline().is_some_and(|d| now >= d) {
            self.clear();
            true
        } else {
            false
        }
    }

    fn clear(&mut self) {
        self.first_event_at = None;
        self.last_event_at = None;
        self.sheet_or_window = false;
    }
}

/// Strict drop-oldest bounded queue for unsolicited pushed observations so
/// chatty UIs cannot cause head-of-line blocking or unbounded memory growth.
#[derive(Debug)]
struct BoundedPushQueue {
    cap: usize,
    items: VecDeque<ObservationEvent>,
    dropped: u64,
}

impl BoundedPushQueue {
    fn new(cap: usize) -> Self {
        Self {
            cap: cap.max(1),
            items: VecDeque::with_capacity(cap.max(1)),
            dropped: 0,
        }
    }

    fn push_drop_oldest(&mut self, event: ObservationEvent) {
        while self.items.len() >= self.cap {
            self.items.pop_front();
            self.dropped = self.dropped.saturating_add(1);
        }
        self.items.push_back(event);
    }

    fn pop(&mut self) -> Option<ObservationEvent> {
        self.items.pop_front()
    }
}

/// Names the test function that stands in for `manvi-desktop ax-watcher`.
#[cfg(test)]
static TEST_AX_WATCHER_FIXTURE: Mutex<Option<&'static str>> = Mutex::new(None);

/// Supervised child process streaming lightweight accessibility change frames
/// for one attached session PID. Dropping it closes stdin and kills/reaps the
/// child via [`SupervisedChild`].
struct AxWatcherProcess {
    _stdin: Option<ChildStdin>,
    child: SupervisedChild,
    queue: Arc<Mutex<VecDeque<AXEvent>>>,
}

impl AxWatcherProcess {
    fn start(
        session_id: String,
        epoch: u64,
        pid: u32,
        tx: mpsc::SyncSender<Event>,
    ) -> Result<Self> {
        #[cfg(test)]
        let fixture = *TEST_AX_WATCHER_FIXTURE.lock().unwrap();
        #[cfg(not(test))]
        let fixture: Option<&'static str> = None;

        let (command, ready_sentinel) = if let Some(test_name) = fixture {
            let exe = std::env::current_exe()
                .map_err(|e| DesktopError::new("helper_start", e.to_string()))?;
            let mut cmd = Command::new(exe);
            cmd.args(["--exact", test_name, "--nocapture"])
                .env("MANVI_TEST_AX_WATCHER", "1")
                .env("MANVI_TEST_AX_PID", pid.to_string());
            (cmd, Some("MANVI_AX_FIXTURE_READY"))
        } else {
            #[cfg(target_os = "macos")]
            {
                let exe = std::env::current_exe()
                    .map_err(|e| DesktopError::new("helper_start", e.to_string()))?;
                let mut cmd = Command::new(exe);
                cmd.arg("ax-watcher")
                    .arg(std::process::id().to_string())
                    .arg(pid.to_string());
                (cmd, None)
            }
            #[cfg(not(target_os = "macos"))]
            {
                let _ = (&session_id, epoch, pid, &tx);
                return Err(error(
                    "unsupported_platform",
                    "AXObserver push notifications are only supported on macOS",
                ));
            }
        };

        Self::spawn(command, session_id, epoch, pid, tx, ready_sentinel)
    }

    fn spawn(
        mut command: Command,
        session_id: String,
        epoch: u64,
        pid: u32,
        tx: mpsc::SyncSender<Event>,
        ready_sentinel: Option<&'static str>,
    ) -> Result<Self> {
        command
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null());
        let mut child = SupervisedChild::new(
            command
                .spawn()
                .map_err(|e| DesktopError::new("helper_start", e.to_string()))?,
        )?;
        let stdin = child.stdin.take();
        let stdout = child
            .stdout
            .take()
            .ok_or_else(|| error("helper_start", "Missing AX watcher output pipe"))?;
        let queue = Arc::new(Mutex::new(VecDeque::with_capacity(AX_EVENT_QUEUE_CAP)));
        let reader_queue = Arc::clone(&queue);
        let (init_tx, init_rx) = mpsc::sync_channel::<Result<()>>(1);

        thread::spawn(move || {
            let mut reader = BufReader::new(stdout);
            if let Some(sentinel) = ready_sentinel {
                let mut saw = false;
                while let Ok(Some(line)) = read_bounded(&mut reader, MAX_REQUEST_BYTES) {
                    if std::str::from_utf8(&line).map(str::trim) == Ok(sentinel) {
                        saw = true;
                        break;
                    }
                }
                if !saw {
                    let _ = init_tx.send(Err(error(
                        "helper_exit",
                        "AX watcher exited before ready sentinel",
                    )));
                    return;
                }
            }
            let handshake = match read_bounded(&mut reader, MAX_REQUEST_BYTES) {
                Ok(Some(bytes)) => match serde_json::from_slice::<Response>(&bytes) {
                    Ok(resp) if resp.ok => Ok(()),
                    Ok(resp) => Err(resp.error.unwrap_or_else(|| {
                        error("helper_protocol", "AX watcher failed without error detail")
                    })),
                    Err(e) => Err(DesktopError::new("helper_protocol", e.to_string())),
                },
                Ok(None) => Err(error("helper_exit", "AX watcher exited during startup")),
                Err(e) => Err(DesktopError::new("helper_transport", e.to_string())),
            };
            let ok = handshake.is_ok();
            if init_tx.send(handshake).is_err() || !ok {
                return;
            }
            while let Ok(Some(bytes)) = read_bounded(&mut reader, MAX_REQUEST_BYTES) {
                let Ok(frame) = serde_json::from_slice::<AXWatcherFrame>(&bytes) else {
                    continue;
                };
                let event = AXEvent {
                    session_id: session_id.clone(),
                    epoch,
                    pid,
                    kind: frame.kind,
                    seq: frame.seq,
                    timestamp_ms: frame.timestamp_ms,
                };
                if let Ok(mut guard) = reader_queue.lock() {
                    if guard.len() >= AX_EVENT_QUEUE_CAP {
                        guard.pop_front();
                    }
                    guard.push_back(event);
                }
                let _ = tx.try_send(Event::AxReady);
            }
        });

        match init_rx.recv_timeout(AX_WATCHER_READY_TIMEOUT) {
            Ok(Ok(())) => Ok(Self {
                _stdin: stdin,
                child,
                queue,
            }),
            Ok(Err(e)) => Err(e),
            Err(mpsc::RecvTimeoutError::Timeout) => Err(error(
                "helper_timeout",
                "AX watcher did not complete startup handshake",
            )),
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                Err(error("helper_exit", "AX watcher stopped during startup"))
            }
        }
    }

    fn is_alive(&mut self) -> bool {
        matches!(self.child.try_wait(), Ok(None))
    }

    fn drain_events(&self) -> Vec<AXEvent> {
        let Ok(mut guard) = self.queue.lock() else {
            return Vec::new();
        };
        guard.drain(..).collect()
    }
}

struct Session {
    run_id: String,
    epoch: u64,
    mode: SessionMode,
    paused: bool,
    window: Window,
    observation: Option<Observation>,
    input_stamp: Option<InputStamp>,
    visual_targets: HashMap<String, (VisualMatch, VisualAnchor)>,
    read_only_targets: Vec<Selector>,
    sandbox: Option<SandboxManifest>,
    protected_regions: Vec<Bounds>,
    approvals: HashMap<String, String>,
    actions: HashMap<(String, Option<String>), (String, Response)>,
    pending: Option<String>,
    /// The helper kept warm between operations; never while one is running.
    worker: Option<SessionWorker>,
    screen_delta: bool,
    delta_state: Option<RegionDelta>,
    overlay: Option<OverlayProcess>,
    ax_watcher: Option<AxWatcherProcess>,
    ax_debounce: AxDebounceState,
    ax_capture_deferred: bool,
}
struct Pending {
    worker: SessionWorker,
    request: Request,
    started: Instant,
    deadline: Duration,
    worker_spawn_ms: u64,
    action_binding: Option<String>,
}
struct AxPending {
    worker: SessionWorker,
    session_id: String,
    epoch: u64,
    started: Instant,
    deadline: Duration,
}
enum Event {
    Request(Request),
    Invalid(DesktopError),
    Done(String, Result<Value>),
    AxReady,
    AxCaptureDone(String, Result<Value>),
    Eof,
}

fn decode<T: DeserializeOwned>(v: Value) -> Result<T> {
    serde_json::from_value(v).map_err(|e| DesktopError::new("invalid_request", e.to_string()))
}
fn output(response: Response) -> Result<()> {
    let mut bytes = serde_json::to_vec(&response)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    if bytes.len() > MAX_RESPONSE_BYTES {
        return output(Response::failure(
            response.id,
            error("response_limit", "Response exceeded the byte limit"),
        ));
    }
    bytes.push(b'\n');
    let stdout = io::stdout();
    let mut writer = stdout.lock();
    writer
        .write_all(&bytes)
        .and_then(|()| writer.flush())
        .map_err(|e| DesktopError::new("transport", e.to_string()))
}

/// Emits one unsolicited observation event frame if its serialized payload fits
/// strictly within [`MAX_PUSH_OBSERVATION_BYTES`]; oversized snapshots are
/// dropped rather than risking a client scanner buffer failure.
fn output_observation_event(event: ObservationEvent) -> Result<bool> {
    let mut bytes = serde_json::to_vec(&event)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    if bytes.len() > MAX_PUSH_OBSERVATION_BYTES || bytes.len() >= MAX_RESPONSE_BYTES {
        return Ok(false);
    }
    bytes.push(b'\n');
    let stdout = io::stdout();
    let mut writer = stdout.lock();
    writer
        .write_all(&bytes)
        .and_then(|()| writer.flush())
        .map_err(|e| DesktopError::new("transport", e.to_string()))?;
    Ok(true)
}
fn output_event(event: BrokerEvent) -> Result<()> {
    let mut bytes = serde_json::to_vec(&event)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    if bytes.len() > MAX_RESPONSE_BYTES {
        return Ok(());
    }
    bytes.push(b'\n');
    let stdout = io::stdout();
    let mut writer = stdout.lock();
    writer
        .write_all(&bytes)
        .and_then(|()| writer.flush())
        .map_err(|e| DesktopError::new("transport", e.to_string()))
}
/// Takes every session's queued watcher events. Each one is written at once as a
/// metadata-only `ax_event` frame, and also arms the debounced semantic capture
/// that is later pushed as an `ax_observation` frame.
fn drain_ax_events(sessions: &mut HashMap<String, Session>) -> Result<()> {
    for session in sessions.values_mut() {
        if session.paused {
            continue;
        }
        let Some(watcher) = &session.ax_watcher else {
            continue;
        };
        for ev in watcher.drain_events() {
            if ev.epoch == session.epoch {
                session.ax_debounce.record(ev.kind, Instant::now());
                output_event(BrokerEvent::ax_event(ev)?)?;
            }
        }
    }
    Ok(())
}
fn read_bounded<R: BufRead>(reader: &mut R, limit: usize) -> io::Result<Option<Vec<u8>>> {
    let mut result = Vec::new();
    loop {
        let chunk = reader.fill_buf()?;
        if chunk.is_empty() {
            return if result.is_empty() {
                Ok(None)
            } else {
                Ok(Some(result))
            };
        }
        let size = chunk
            .iter()
            .position(|b| *b == b'\n')
            .map_or(chunk.len(), |i| i + 1);
        if result.len().saturating_add(size) > limit {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "NDJSON frame exceeds byte limit",
            ));
        }
        let finished = chunk[size - 1] == b'\n';
        result.extend_from_slice(&chunk[..size]);
        reader.consume(size);
        if finished {
            return Ok(Some(result));
        }
    }
}

/// What runs a script that names no interpreter, as the sandbox of this OS has it.
const DEFAULT_SHELL: &str = if cfg!(windows) { "cmd.exe" } else { "/bin/sh" };

/// Runs a script action in the sandbox of this OS, or refuses. There is no way
/// to run one without.
fn run_script(request: WorkerRequest) -> Result<Value> {
    #[cfg(target_os = "linux")]
    use desktop_linux::execute_sandboxed_script;
    #[cfg(target_os = "macos")]
    use desktop_macos::execute_sandboxed_script;
    #[cfg(target_os = "windows")]
    use desktop_windows::execute_sandboxed_script;
    #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "linux")))]
    fn execute_sandboxed_script(_: &Action, _: &SandboxManifest) -> Result<Receipt> {
        Err(error(
            "sandbox_unavailable",
            "This OS has no script sandbox",
        ))
    }

    let action = request
        .action
        .ok_or_else(|| error("invalid_request", "Action required"))?;
    let manifest = request.sandbox.ok_or_else(|| {
        error(
            "sandbox_required",
            "Session has no sandbox manifest for script execution",
        )
    })?;
    let receipt = match request.mode {
        SessionMode::Drive | SessionMode::Background => {
            execute_sandboxed_script(&action, &manifest)?
        }
        SessionMode::DryRun => {
            action.validate_dispatch()?;
            manifest.scoped_to(&action.effect)?;
            Receipt::dry_run(&action)
        }
        SessionMode::Guide => {
            return Err(error("mode_violation", "Guide sessions run no scripts"));
        }
    };
    serde_json::to_value(receipt).map_err(|e| DesktopError::new("serialization", e.to_string()))
}

fn platform(request: WorkerRequest) -> Result<Value> {
    if request.op == "resolve_target" {
        let window = request
            .window
            .ok_or_else(|| error("invalid_request", "Window required"))?;
        let anchor = request
            .visual_anchor
            .ok_or_else(|| error("invalid_request", "Visual anchor required"))?;
        let capture = request
            .capture
            .ok_or_else(|| error("invalid_request", "Observation pixels required"))?;
        let observation_id = request
            .observation_id
            .ok_or_else(|| error("invalid_request", "Observation identity required"))?;
        let visual = resolve_visual(&window, &capture, &anchor, &observation_id)?;
        return serde_json::to_value(ResolvedTarget::Visual { visual })
            .map_err(|e| DesktopError::new("serialization", e.to_string()));
    }

    if request.op == "act" && request.action.as_ref().is_some_and(|a| a.kind.is_script()) {
        return run_script(request);
    }

    #[cfg(target_os = "macos")]
    {
        desktop_macos::execute(request)
    }
    #[cfg(target_os = "windows")]
    {
        desktop_windows::execute(request)
    }
    #[cfg(target_os = "linux")]
    {
        desktop_linux::execute(request)
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "linux")))]
    {
        let _ = request;
        Err(error(
            "unsupported_platform",
            "This executable has no backend for this OS",
        ))
    }
}

fn run_overlay_platform() -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        desktop_macos::run_overlay_worker()
    }
    #[cfg(target_os = "windows")]
    {
        desktop_windows::run_overlay_worker()
    }
    #[cfg(target_os = "linux")]
    {
        desktop_linux::run_overlay_worker()
    }
    #[cfg(not(any(target_os = "macos", target_os = "windows", target_os = "linux")))]
    {
        Err(error(
            "unsupported_platform",
            "This executable has no overlay backend for this OS",
        ))
    }
}

fn run_ax_watcher_platform(target_pid: u32) -> Result<()> {
    #[cfg(target_os = "macos")]
    {
        desktop_macos::run_ax_watcher(target_pid)
    }
    #[cfg(not(target_os = "macos"))]
    {
        let _ = target_pid;
        Err(error(
            "unsupported_platform",
            "Accessibility push watcher is only supported on macOS",
        ))
    }
}

pub fn run() -> Result<()> {
    match std::env::args().nth(1).as_deref() {
        Some("--version" | "-V" | "-v" | "version") => {
            let payload = json!({
                "ok": true,
                "id": "manvi-desktop",
                "component": "manvi-desktop",
                "version": env!("CARGO_PKG_VERSION"),
                "protocol_version": desktop_core::PROTOCOL_VERSION,
            });
            println!("{payload}");
            Ok(())
        }
        Some("worker") => serve_worker(),
        Some("overlay-worker") => {
            let broker_pid = std::env::args()
                .nth(2)
                .and_then(|pid| pid.parse().ok())
                .ok_or_else(|| {
                    error(
                        "parent_missing",
                        "Native overlay worker requires its supervisor identity",
                    )
                })?;
            watch_parent(broker_pid)?;
            run_overlay_platform()
        }
        Some("ax-watcher") => {
            let broker_pid = std::env::args()
                .nth(2)
                .and_then(|pid| pid.parse().ok())
                .ok_or_else(|| {
                    error(
                        "parent_missing",
                        "Native AX watcher requires its supervisor identity",
                    )
                })?;
            let target_pid = std::env::args()
                .nth(3)
                .and_then(|pid| pid.parse().ok())
                .ok_or_else(|| error("invalid_pid", "Native AX watcher requires a target PID"))?;
            watch_parent(broker_pid)?;
            run_ax_watcher_platform(target_pid)
        }
        Some("probe") => {
            let value = platform(WorkerRequest {
                op: "probe".into(),
                ..WorkerRequest::default()
            })?;
            output(Response::success("probe", value))
        }
        Some("serve") => serve(),
        _ => Err(error("usage", "Usage: manvi-desktop serve | probe")),
    }
}

/// Answers one request line at a time until the broker closes the pipe. The
/// supervisor named by the first request stays the supervisor.
fn serve_worker() -> Result<()> {
    let mut reader = BufReader::new(io::stdin());
    let mut supervisor = None;
    while let Some(bytes) = read_bounded(&mut reader, MAX_WORKER_REQUEST_BYTES)
        .map_err(|e| DesktopError::new("transport", e.to_string()))?
    {
        let request: WorkerRequest = serde_json::from_slice(&bytes)
            .map_err(|e| DesktopError::new("invalid_request", e.to_string()))?;
        let broker_pid = request.broker_pid.ok_or_else(|| {
            error(
                "parent_missing",
                "Native worker requires its supervisor identity",
            )
        })?;
        match supervisor {
            None => {
                watch_parent(broker_pid)?;
                supervisor = Some(broker_pid);
            }
            Some(known) if known != broker_pid => {
                return Err(error(
                    "parent_missing",
                    "Native worker supervisor identity changed",
                ));
            }
            Some(_) => {}
        }
        output(match platform(request) {
            Ok(value) => Response::success("worker", value),
            Err(e) => Response::failure("worker", e),
        })?;
    }
    if supervisor.is_none() {
        return Err(error("invalid_request", "Missing worker request"));
    }
    Ok(())
}

/// Names the test function that stands in for `manvi-desktop worker`.
#[cfg(test)]
static TEST_WORKER_FIXTURE: std::sync::Mutex<Option<&'static str>> = std::sync::Mutex::new(None);

fn spawn_worker(
    tx: mpsc::SyncSender<Event>,
    lease: Option<&std::fs::File>,
) -> Result<SessionWorker> {
    spawn_worker_mode(tx, lease, false)
}

fn spawn_worker_mode(
    tx: mpsc::SyncSender<Event>,
    lease: Option<&std::fs::File>,
    ax_capture: bool,
) -> Result<SessionWorker> {
    let exe =
        std::env::current_exe().map_err(|e| DesktopError::new("helper_start", e.to_string()))?;
    let mut command = Command::new(exe);
    #[cfg(test)]
    if let Some(test_name) = *TEST_WORKER_FIXTURE.lock().unwrap() {
        command
            .args(["--exact", test_name, "--nocapture"])
            .env("MANVI_TEST_PERSISTENT_WORKER", "1");
        return SessionWorker::spawn_inner(
            command,
            tx,
            lease,
            Some("MANVI_FIXTURE_READY"),
            ax_capture,
        );
    }
    command.arg("worker");
    if ax_capture {
        SessionWorker::spawn_ax_capture(command, tx, lease)
    } else {
        SessionWorker::spawn(command, tx, lease)
    }
}

/// Sends one request to `warm` when it is still alive, else to a new helper.
fn start(
    request: Request,
    worker_request: WorkerRequest,
    tx: mpsc::SyncSender<Event>,
    binding: Option<String>,
    lease: Option<&std::fs::File>,
    warm: Option<SessionWorker>,
) -> Result<Pending> {
    if worker_request.op != "probe" && lease.is_none() {
        return Err(error(
            "input_lease",
            "Attached native work requires an input lease",
        ));
    }
    let mut bytes = serde_json::to_vec(&worker_request)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    bytes.push(b'\n');
    if bytes.len() > MAX_WORKER_REQUEST_BYTES {
        return Err(error("request_limit", "Worker request exceeds byte limit"));
    }
    // A script has a time limit of its own; this one only has to be longer.
    let script_time = match (&worker_request.sandbox, &worker_request.action) {
        (Some(manifest), Some(action)) => manifest.effective_timeout_ms(action.timeout_ms),
        _ => 0,
    };
    let deadline = HELPER_TIMEOUT + Duration::from_millis(script_time);
    // A driver that stopped took nothing, so sending again cannot repeat work.
    let warm = warm.and_then(|mut worker| {
        (worker.is_alive() && worker.send(request.id.clone(), bytes.clone()).is_ok())
            .then_some(worker)
    });
    // A warm helper costs no start at all.
    let mut worker_spawn_ms = 0;
    let worker = match warm {
        Some(worker) => worker,
        None => {
            let spawn_started = Instant::now();
            let mut worker = spawn_worker(tx, lease)?;
            worker_spawn_ms = elapsed_ms(spawn_started);
            worker.send(request.id.clone(), bytes)?;
            worker
        }
    };
    Ok(Pending {
        worker,
        request,
        started: Instant::now(),
        deadline,
        worker_spawn_ms,
        action_binding: binding,
    })
}

/// Keeps busy plus warm helpers within `MAX_HELPERS`: a request about to need a
/// new process ends the longest-idle helper of another session first.
fn evict_warm_worker(sessions: &mut HashMap<String, Session>, busy: usize, keep: Option<&str>) {
    let warm = sessions.values().filter(|s| s.worker.is_some()).count();
    let reuses = keep
        .and_then(|id| sessions.get(id))
        .is_some_and(|s| s.worker.is_some());
    if reuses || busy + warm < MAX_HELPERS {
        return;
    }
    if let Some(session) = sessions
        .values_mut()
        .filter(|s| s.worker.is_some())
        .min_by_key(|s| s.worker.as_ref().map(|w| w.idle_since))
    {
        session.worker = None;
    }
}

fn context<'a>(
    sessions: &'a mut HashMap<String, Session>,
    request: &Request,
) -> Result<&'a mut Session> {
    let id = request
        .session_id
        .as_ref()
        .ok_or_else(|| error("session_required", "A session ID is required"))?;
    let session = sessions.get_mut(id).ok_or_else(|| {
        error(
            "session_missing",
            "Session does not exist in this broker instance",
        )
    })?;
    if request.run_id.as_ref() != Some(&session.run_id) {
        return Err(error("run_mismatch", "Session belongs to another run"));
    }
    if request.epoch != Some(session.epoch) {
        return Err(error("stale_epoch", "Control epoch changed"));
    }
    Ok(session)
}
fn observation<'a>(session: &'a Session, id: &str) -> Result<&'a Observation> {
    let observed = session
        .observation
        .as_ref()
        .filter(|o| o.observation_id == id)
        .ok_or_else(|| {
            error(
                "stale_observation",
                "Observe the window again before resolving or acting",
            )
        })?;
    if now_ms().saturating_sub(observed.captured_at_ms) > OBSERVATION_TTL_MS {
        return Err(error(
            "stale_observation",
            "Observation age exceeded the allowed limit",
        ));
    }
    Ok(observed)
}

fn owns_input(request: &Request) -> bool {
    matches!(request.op.as_str(), "act" | "human_act" | "focus")
        || (request.op == "attach"
            && request.payload.get("focus").and_then(Value::as_bool) == Some(true))
}

fn dispatch(
    request: &Request,
    sessions: &mut HashMap<String, Session>,
    pending: &mut HashMap<String, Pending>,
    tx: &mpsc::SyncSender<Event>,
    counter: &mut u64,
    lease: &mut Option<std::fs::File>,
) -> Result<Option<Value>> {
    let make_worker = |op: &str| WorkerRequest {
        op: op.into(),
        broker_pid: Some(std::process::id()),
        ..WorkerRequest::default()
    };
    if request.id.is_empty() || request.id.len() > 160 {
        return Err(error(
            "invalid_id",
            "Request ID must be nonempty and bounded",
        ));
    }
    if pending.len() >= MAX_HELPERS
        && !matches!(
            request.op.as_str(),
            "pause" | "detach" | "cancel" | "subscribe_ax" | "unsubscribe_ax"
        )
    {
        return Err(error(
            "broker_busy",
            "Native helper concurrency limit reached",
        ));
    }
    if matches!(
        request.op.as_str(),
        "probe" | "attach" | "focus" | "observe" | "resolve_target" | "act" | "human_act"
    ) {
        evict_warm_worker(sessions, pending.len(), request.session_id.as_deref());
    }
    if request.op == "cancel" {
        #[derive(serde::Deserialize)]
        #[serde(deny_unknown_fields)]
        struct Payload {
            request_id: String,
        }
        let payload: Payload = decode(request.payload.clone())?;
        if payload.request_id.is_empty() || payload.request_id.len() > 160 {
            return Err(error(
                "invalid_id",
                "Target request ID must be nonempty and bounded",
            ));
        }
        let Some(pending_op) = pending.get(&payload.request_id) else {
            return Ok(Some(json!({
                "cancelled": false,
                "request_id": payload.request_id,
            })));
        };
        let target_op = pending_op.request.op.clone();
        let target_session_id = pending_op.request.session_id.clone();
        if !matches!(target_op.as_str(), "probe" | "observe" | "resolve_target") {
            return Err(error(
                "cancel_unsupported",
                "Only read-only helper operations can be cancelled",
            ));
        }
        if target_session_id.is_some() {
            let session = context(sessions, request)?;
            if request.session_id != target_session_id
                || session.pending.as_deref() != Some(payload.request_id.as_str())
            {
                return Err(error(
                    "session_mismatch",
                    "Target request does not belong to this session",
                ));
            }
            session.pending = None;
        } else if request.session_id.is_some() {
            return Err(error(
                "session_mismatch",
                "Target request is not scoped to a session",
            ));
        }
        if let Some(mut operation) = pending.remove(&payload.request_id) {
            terminate(&mut operation.worker.child)?;
            let response = Response::failure(
                operation.request.id.clone(),
                error("cancelled", "Native read-only operation cancelled"),
            );
            output(response)?;
        }
        return Ok(Some(json!({
            "cancelled": true,
            "request_id": payload.request_id,
        })));
    }
    if request.op == "probe" {
        pending.insert(
            request.id.clone(),
            start(
                request.clone(),
                make_worker("probe"),
                tx.clone(),
                None,
                None,
                None,
            )?,
        );
        return Ok(None);
    }
    if request.op == "attach" {
        if sessions.len()
            + pending
                .values()
                .filter(|p| p.request.op == "attach")
                .count()
            >= MAX_SESSIONS
        {
            return Err(error("session_limit", "Session limit reached"));
        }
        if request
            .run_id
            .as_ref()
            .is_none_or(|s| s.is_empty() || s.len() > 160)
        {
            return Err(error("run_required", "Attach requires a bounded run_id"));
        }
        let attach: Attach = decode(request.payload.clone())?;
        if attach.capabilities.len() > 16 {
            return Err(error("policy_limit", "Too many requested capabilities"));
        }
        if attach.mode != SessionMode::Drive && attach.focus {
            return Err(error(
                "mode_violation",
                "Window activation is not allowed in this session mode",
            ));
        }
        if let Some(sandbox) = &attach.sandbox {
            sandbox.validate()?;
        }
        if attach.read_only_targets.len() > 64 {
            return Err(error("policy_limit", "Too many read-only target selectors"));
        }
        if attach.protected_regions.len() > 64 {
            return Err(error("policy_limit", "Too many protected regions"));
        }
        if attach.protected_regions.iter().any(|r| !r.valid()) {
            return Err(error(
                "invalid_policy",
                "A protected region must be a rectangle with an area",
            ));
        }
        for selector in &attach.read_only_targets {
            selector.validate()?;
            if selector.visual.is_some() {
                return Err(error(
                    "invalid_policy",
                    "Visual input always requires explicit approval",
                ));
            }
            // A tree position alone names whatever control sits there next.
            if selector.name.is_none() && selector.identifier.is_none() {
                return Err(error(
                    "invalid_policy",
                    "A read-only target must be named by its name or identifier",
                ));
            }
        }
        if attach.focus && pending.values().any(|p| owns_input(&p.request)) {
            return Err(error(
                "input_owned",
                "Another operation currently owns desktop input",
            ));
        }
        let mut worker = make_worker("attach");
        worker.mode = attach.mode;
        worker.attach = Some(attach);
        if lease.is_none() {
            *lease = Some(input_lease()?);
        }
        pending.insert(
            request.id.clone(),
            start(
                request.clone(),
                worker,
                tx.clone(),
                None,
                lease.as_ref(),
                None,
            )?,
        );
        return Ok(None);
    }
    let session = context(sessions, request)?;
    if session.mode == SessionMode::Guide && !is_guide_op(&request.op) {
        return Err(error(
            "mode_violation",
            "Guide sessions only observe and draw overlays",
        ));
    }
    if request.op == "subscribe_ax" {
        let session_id = request
            .session_id
            .clone()
            .ok_or_else(|| error("session_required", "A session ID is required"))?;
        if session.paused {
            return Err(error(
                "human_control",
                "Cannot subscribe to AX updates while automation is paused",
            ));
        }
        // Reuse a live watcher; one that died is replaced, not reported as live.
        let alive = session
            .ax_watcher
            .as_mut()
            .is_some_and(AxWatcherProcess::is_alive);
        if !alive {
            session.ax_watcher = None;
            let watcher = AxWatcherProcess::start(
                session_id.clone(),
                session.epoch,
                session.window.pid,
                tx.clone(),
            )?;
            session.ax_watcher = Some(watcher);
            session.ax_debounce.clear();
            session.ax_capture_deferred = false;
        }
        return Ok(Some(json!({
            "subscribed": true,
            "pid": session.window.pid,
            "session_id": session_id,
            "epoch": session.epoch,
        })));
    }
    if request.op == "unsubscribe_ax" {
        let session_id = request
            .session_id
            .clone()
            .ok_or_else(|| error("session_required", "A session ID is required"))?;
        session.ax_watcher = None;
        session.ax_debounce.clear();
        session.ax_capture_deferred = false;
        return Ok(Some(json!({
            "subscribed": false,
            "session_id": session_id,
            "epoch": session.epoch,
        })));
    }
    if request.op == "pause" || request.op == "detach" {
        let mut uncertain = false;
        // Control leaves automation: no helper of this session stays behind.
        session.worker = None;
        session.overlay = None;
        session.ax_watcher = None;
        session.ax_debounce.clear();
        session.ax_capture_deferred = false;
        if let Some(id) = session.pending.take()
            && let Some(mut operation) = pending.remove(&id)
        {
            uncertain = matches!(operation.request.op.as_str(), "act" | "human_act");
            terminate(&mut operation.worker.child)?;
            let mut failure = error(
                "cancelled",
                "Native operation cancelled during control transfer",
            );
            if uncertain {
                failure.delivery = Delivery::Unknown;
            }
            let response = Response::failure(operation.request.id.clone(), failure);
            if let (Some(binding), Ok(action)) = (
                operation.action_binding,
                decode::<Action>(operation.request.payload),
            ) {
                session.actions.insert(
                    (action.action_id, action.recovery_scope),
                    (binding, response.clone()),
                );
            }
            output(response)?;
        }
        session.epoch = session
            .epoch
            .checked_add(1)
            .ok_or_else(|| error("epoch_exhausted", "Control epoch exhausted"))?;
        session.paused = true;
        session.observation = None;
        session.input_stamp = None;
        session.visual_targets.clear();
        session.approvals.clear();
        if let Some(delta) = &mut session.delta_state {
            delta.reset();
        }
        let result = json!({"epoch":session.epoch,"paused":true,"uncertain_delivery":uncertain});
        if request.op == "detach" {
            sessions.remove(
                request
                    .session_id
                    .as_ref()
                    .ok_or_else(|| error("session_required", "Session required"))?,
            );
        }
        return Ok(Some(result));
    }
    if session.pending.is_some() {
        return Err(error(
            "session_busy",
            "A native operation is already in progress for this session",
        ));
    }
    match request.op.as_str() {
        "focus" => {
            if session.mode != SessionMode::Drive {
                return Err(error(
                    "mode_violation",
                    "Window activation is not allowed in this session mode",
                ));
            }
            if pending.values().any(|p| owns_input(&p.request)) {
                return Err(error(
                    "input_owned",
                    "Another native operation currently owns desktop input",
                ));
            }
            session.observation = None;
            session.input_stamp = None;
            session.visual_targets.clear();
            session.approvals.clear();
            if let Some(delta) = &mut session.delta_state {
                delta.reset();
            }
            let mut worker = make_worker("focus");
            worker.window = Some(session.window.clone());
            pending.insert(
                request.id.clone(),
                start(
                    request.clone(),
                    worker,
                    tx.clone(),
                    None,
                    lease.as_ref(),
                    session.worker.take(),
                )?,
            );
            session.pending = Some(request.id.clone());
            Ok(None)
        }
        "observe" => {
            let payload: ObservePayload = decode_or_default(request.payload.clone())?;
            if payload.delta_base.as_ref().is_some_and(|id| id.len() > 160) {
                return Err(error("invalid_id", "Delta base must be bounded"));
            }
            let mut worker = make_worker("observe");
            worker.window = Some(session.window.clone());
            worker.protected_regions = session.protected_regions.clone();
            worker.mode = session.mode;
            worker.observe_mode = payload.mode;
            if payload.delta && !payload.full && payload.mode.is_bracketed() {
                worker.previous = previous_observation(session)?;
            }
            if !session.paused {
                worker.expected_input = session.input_stamp.clone();
            }
            pending.insert(
                request.id.clone(),
                start(
                    request.clone(),
                    worker,
                    tx.clone(),
                    None,
                    lease.as_ref(),
                    session.worker.take(),
                )?,
            );
            session.pending = Some(request.id.clone());
            Ok(None)
        }
        "resolve" | "resolve_target" => {
            #[derive(serde::Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Payload {
                observation_id: String,
                selector: Selector,
            }
            let payload: Payload = decode(request.payload.clone())?;
            let observed = observation(session, &payload.observation_id)?;
            if !observed.complete {
                return Err(error(
                    "observation_incomplete",
                    "Cannot claim selector uniqueness from a truncated tree",
                ));
            }
            payload.selector.validate()?;
            if let Some(anchor) = payload.selector.visual {
                if request.op != "resolve_target" {
                    return Err(error(
                        "visual_target_required",
                        "Visual anchors require resolve_target",
                    ));
                }
                if session.visual_targets.len() >= 64 {
                    return Err(error(
                        "target_limit",
                        "Visual target cache is full; observe again",
                    ));
                }
                let window = observed.os_window()?;
                let capture = observed.pixels().cloned().ok_or_else(|| {
                    error(
                        "visual_capture_required",
                        "Visual anchors require a bracketed observation with a screenshot",
                    )
                })?;
                let mut worker = make_worker("resolve_target");
                worker.window = Some(window);
                worker.capture = Some(capture);
                worker.observation_id = Some(payload.observation_id);
                worker.visual_anchor = Some(anchor);
                pending.insert(
                    request.id.clone(),
                    start(
                        request.clone(),
                        worker,
                        tx.clone(),
                        None,
                        lease.as_ref(),
                        session.worker.take(),
                    )?,
                );
                session.pending = Some(request.id.clone());
                return Ok(None);
            }
            let node = resolve(&observed.nodes, &payload.selector)?;
            if request.op == "resolve_target" {
                return Ok(Some(json!({"kind":"semantic","node":node})));
            }
            Ok(Some(json!({"target_id":node.id,"node":node})))
        }
        "resume" => {
            #[derive(serde::Deserialize)]
            #[serde(deny_unknown_fields)]
            struct Payload {
                observation_id: String,
            }
            let payload: Payload = decode(request.payload.clone())?;
            observation(session, &payload.observation_id)?;
            if !session.paused {
                return Err(error(
                    "not_paused",
                    "Session is already controlled by automation",
                ));
            }
            session.paused = false;
            session.epoch = session
                .epoch
                .checked_add(1)
                .ok_or_else(|| error("epoch_exhausted", "Control epoch exhausted"))?;
            session.observation = None;
            session.visual_targets.clear();
            session.approvals.clear();
            if let Some(delta) = &mut session.delta_state {
                delta.reset();
            }
            Ok(Some(json!({"epoch":session.epoch,"paused":false})))
        }
        "overlay" => {
            if session.mode != SessionMode::Guide {
                return Err(error(
                    "mode_violation",
                    "Overlay is only available in guide sessions",
                ));
            }
            let command: OverlayCommand = decode(request.payload.clone())?;
            command.validate()?;
            if let Some(id) = &command.observation_id {
                observation(session, id)?;
            }
            if command.verb == OverlayVerb::Clear {
                session.overlay = None;
                return serde_json::to_value(command.receipt())
                    .map(Some)
                    .map_err(|e| error("serialization", e.to_string()));
            }
            let mut process = match session.overlay.take() {
                Some(process) => process,
                None => OverlayProcess::start()?,
            };
            let shown = process.send(&command, OVERLAY_TIMEOUT)?;
            session.overlay = Some(process);
            Ok(Some(shown))
        }
        "approve" | "act" | "human_act" => {
            if session.mode == SessionMode::DryRun && request.op == "human_act" {
                return Err(error(
                    "mode_violation",
                    "Dry-run sessions cannot dispatch human input",
                ));
            }
            let action: Action = decode(request.payload.clone())?;
            action.validate()?;
            let session_id = request
                .session_id
                .as_deref()
                .ok_or_else(|| error("session_required", "Session required"))?;
            let binding = action.binding(session_id, &session.run_id, session.epoch)?;
            let action_key = (action.action_id.clone(), action.recovery_scope.clone());
            if matches!(request.op.as_str(), "act" | "human_act")
                && let Some((previous, response)) = session.actions.get(&action_key)
            {
                if previous != &binding {
                    return Err(error(
                        "action_id_conflict",
                        "Action ID was already used with different inputs or context",
                    ));
                }
                let mut response = response.clone();
                response.id = request.id.clone();
                output(response)?;
                return Ok(None);
            }
            if request.op == "act" && session.paused {
                return Err(error(
                    "human_control",
                    "Automation is paused; resume requires a fresh observation",
                ));
            }
            if request.op == "human_act" && !session.paused {
                return Err(error(
                    "automation_control",
                    "Human input requires pausing automation first",
                ));
            }
            if action.kind.is_dom() {
                return Err(error(
                    "unsupported_action",
                    "DOM actions require a browser DOM adapter",
                ));
            }
            let observed = observation(session, &action.observation_id)?;
            if !observed.complete {
                return Err(error(
                    "observation_incomplete",
                    "Cannot act using an incomplete observation",
                ));
            }
            // The helper compares with a new accessibility walk, which has no
            // recognized text in it.
            let expected_nodes = accessibility_nodes(&observed.nodes);
            let expected_state = state_fingerprint(&expected_nodes)?;
            // A script has no target on the screen, only the limits of the session.
            let sandbox = if action.kind.is_script() {
                let manifest = session.sandbox.clone().ok_or_else(|| {
                    error(
                        "sandbox_required",
                        "Session has no sandbox manifest for script execution",
                    )
                })?;
                resolve_script_invocation(&action, &manifest, DEFAULT_SHELL)?;
                Some(manifest)
            } else {
                None
            };
            let (target, visual_anchor) = if sandbox.is_some() {
                (None, None)
            } else if let Some((visual, anchor)) = session.visual_targets.get(&action.target_id) {
                if !matches!(action.kind, desktop_core::ActionKind::Click)
                    || action.x.is_some()
                    || action.y.is_some()
                    || action.text.is_some()
                    || action.scroll_y.is_some()
                    || action.modifiers.is_some()
                    || action.key.is_some()
                {
                    return Err(error(
                        "invalid_action",
                        "Visual targets accept only their bound click offset",
                    ));
                }
                (
                    Some(ResolvedTarget::Visual {
                        visual: visual.clone(),
                    }),
                    Some(anchor.clone()),
                )
            } else {
                let node = observed
                    .nodes
                    .iter()
                    .find(|n| n.id == action.target_id)
                    .ok_or_else(|| {
                        error(
                            "target_missing",
                            "Target does not belong to this observation",
                        )
                    })?
                    .clone();
                if node.source.as_deref() == Some(OCR_TEXT_SOURCE) {
                    if !matches!(action.kind, desktop_core::ActionKind::Click)
                        || action.x.is_some()
                        || action.y.is_some()
                    {
                        return Err(error(
                            "invalid_action",
                            "Recognized text accepts only a click on its middle",
                        ));
                    }
                    let (visual, anchor) = click_target(
                        &observed.os_window()?,
                        observed.pixels().ok_or_else(|| {
                            error(
                                "visual_capture_required",
                                "Recognized text has no pixels to click on",
                            )
                        })?,
                        &node,
                        &observed.observation_id,
                    )?;
                    (Some(ResolvedTarget::Visual { visual }), Some(anchor))
                } else {
                    (Some(ResolvedTarget::Semantic { node }), None)
                }
            };
            let needs_approval = match &target {
                // What is declared to read gets nothing writable, see `scoped_to`.
                None => action.effect == Effect::Change,
                Some(ResolvedTarget::Visual { .. }) => true,
                Some(ResolvedTarget::Semantic { node }) => {
                    // Recognized text often repeats a control's name; it must not
                    // make a trusted selector ambiguous, nor ever satisfy one.
                    let nodes = accessibility_nodes(&observed.nodes);
                    action.effect == Effect::Change
                        || !session
                            .read_only_targets
                            .iter()
                            .any(|s| resolve(&nodes, s).is_ok_and(|n| n.id == node.id))
                }
            };
            if request.op == "approve" {
                if session.approvals.len() >= 16 {
                    return Err(error(
                        "approval_limit",
                        "Approval limit reached; observe again to invalidate old approvals",
                    ));
                }
                *counter += 1;
                let id = format!("approval-{}-{counter}", now_ms());
                session.approvals.insert(id.clone(), binding);
                return Ok(Some(
                    json!({"approval_id":id,"epoch":session.epoch,"single_use":true}),
                ));
            }
            if pending.values().any(|p| owns_input(&p.request)) {
                return Err(error(
                    "input_owned",
                    "Another session currently owns desktop input",
                ));
            }
            if needs_approval {
                let approval = action
                    .approval_id
                    .as_ref()
                    .and_then(|id| session.approvals.remove(id));
                if approval.as_ref() != Some(&binding) {
                    return Err(error(
                        "approval_required",
                        "A single-use approval for this exact action is required",
                    ));
                }
            }
            if session.actions.len() >= 4096 {
                return Err(error(
                    "action_limit",
                    "Session action journal is full; start a new session",
                ));
            }
            let mut worker = make_worker("act");
            worker.mode = session.mode;
            worker.window = Some(session.window.clone());
            worker.action = Some(action);
            worker.target = target;
            worker.sandbox = sandbox;
            worker.visual_anchor = visual_anchor;
            worker.expected_state = Some(expected_state);
            worker.expected_nodes = Some(expected_nodes);
            worker.expected_input = session.input_stamp.clone();
            pending.insert(
                request.id.clone(),
                start(
                    request.clone(),
                    worker,
                    tx.clone(),
                    Some(binding),
                    lease.as_ref(),
                    session.worker.take(),
                )?,
            );
            session.pending = Some(request.id.clone());
            Ok(None)
        }
        _ => Err(error("unknown_operation", "Unknown broker operation")),
    }
}

/// Payload of `observe`. Absent or null means a full observation.
#[derive(Debug, Default, serde::Deserialize)]
#[serde(default, deny_unknown_fields)]
struct ObservePayload {
    /// Accept "unchanged" when the accessibility tree and window are the same.
    /// Off by default: pixels no accessibility node describes can differ.
    delta: bool,
    /// Overrides `delta`: take new pixels whatever the tree says.
    full: bool,
    /// The observation whose frame the client holds as `screen.delta` baseline.
    delta_base: Option<String>,
    /// `semantic` asks for one tree walk and no pixels.
    mode: ObservationMode,
}
fn decode_or_default<T: DeserializeOwned + Default>(v: Value) -> Result<T> {
    if v.is_null() {
        return Ok(T::default());
    }
    decode(v)
}

/// What a delta observation may be compared with. An observation past half its
/// lifetime is not offered: "unchanged" keeps the old capture time, and a tree
/// that never changes must still yield new pixels before the old ones expire.
fn previous_observation(session: &Session) -> Result<Option<PreviousObservation>> {
    let Some(observed) = &session.observation else {
        return Ok(None);
    };
    if !observed.complete
        || observed.pixels().is_none()
        || now_ms().saturating_sub(observed.captured_at_ms) > OBSERVATION_TTL_MS / 2
    {
        return Ok(None);
    }
    Ok(Some(PreviousObservation {
        observation_id: observed.observation_id.clone(),
        state: state_fingerprint(&accessibility_nodes(&observed.nodes))?,
        window: observed.os_window()?,
    }))
}

/// Completes an "unchanged" answer with the pixels it refers to and the time
/// they were captured. They were not read again, so that time must not move.
fn adopt_previous_pixels(session: &Session, observed: &mut Observation) -> Result<()> {
    let previous = session
        .observation
        .as_ref()
        .filter(|o| Some(&o.observation_id) == observed.delta_from_observation_id.as_ref())
        .ok_or_else(|| {
            error(
                "stale_observation",
                "The observation this answer refers to is no longer held",
            )
        })?;
    observed.screenshot = previous.screenshot.clone();
    observed.captured_at_ms = previous.captured_at_ms;
    // So was the text read from them.
    let recognized = previous.nodes.iter().filter(|n| n.source.is_some());
    observed.nodes.extend(recognized.cloned());
    observed.ocr_error = previous.ocr_error.clone();
    Ok(())
}

fn cache_visual_target(
    session: &mut Session,
    mut visual: VisualMatch,
    anchor: VisualAnchor,
    counter: &mut u64,
) -> Result<Value> {
    *counter += 1;
    // Neither the public identity nor any public digest may encode raw pixels:
    // protected regions could otherwise be guessed via a hash oracle.
    visual.target_id = format!("visual-{}-{counter}", now_ms());
    let mut public = visual.clone();
    public.frame_sha256.clear();
    let value = serde_json::to_value(ResolvedTarget::Visual { visual: public })
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    session
        .visual_targets
        .insert(visual.target_id.clone(), (visual, anchor));
    Ok(value)
}

fn cache_observation(session: &mut Session, mut observed: Observation) -> Result<Value> {
    // Input counters never cross the native privacy boundary. Keep the baseline
    // after our own actions so intervening hardware input cannot be forgotten by
    // merely requesting another observation.
    session.input_stamp = observed.input_stamp.take();
    let window = observed.surface.os_window();
    if let Some(window) = &window {
        session.window = window.clone();
    }
    session.approvals.clear();
    session.visual_targets.clear();
    // Without pixels there is nothing to encode, and the frame the client holds
    // stays the baseline.
    let mut value = if session.screen_delta && observed.mode.is_bracketed() {
        let delta = session.delta_state.get_or_insert_with(RegionDelta::new);
        let ts = if observed.captured_at_ms > 0 {
            observed.captured_at_ms
        } else {
            now_ms()
        };
        let wire = delta.encode_observation(&observed, ts)?;
        serde_json::to_value(&wire)
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?
    } else {
        serde_json::to_value(&observed)
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?
    };
    // Clients from before `surface` read the window here, as on attach and focus.
    if let Some(window) = window {
        value["window"] = serde_json::to_value(window)
            .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    }
    // Always retain the full uncropped observation in broker memory for visual
    // target matching (`resolve_target`).
    session.observation = Some(observed);
    Ok(value)
}

fn suspend_external_interaction(session: &mut Session, response: &Response) {
    if response
        .error
        .as_ref()
        .is_some_and(|e| e.code == "external_interaction")
    {
        // Do not invisibly advance epoch: the host receives the explicit error
        // and calls pause to acquire the next epoch for reconciliation.
        session.paused = true;
        session.worker = None;
        session.ax_watcher = None;
        session.ax_debounce.clear();
        session.ax_capture_deferred = false;
        session.observation = None;
        session.input_stamp = None;
        session.visual_targets.clear();
        session.approvals.clear();
        if let Some(delta) = &mut session.delta_state {
            delta.reset();
        }
    }
}

fn completed(
    operation: Pending,
    result: Result<Value>,
    sessions: &mut HashMap<String, Session>,
    counter: &mut u64,
    lease: &mut Option<std::fs::File>,
    pending: &HashMap<String, Pending>,
) -> Result<()> {
    let Pending {
        worker,
        request,
        action_binding,
        ..
    } = operation;
    // The helper answers only after native work finishes, so an answer leaves it
    // idle and fit for the next request. A transport failure or a timeout does
    // not, and a probe has no session to keep one for; those are reaped here.
    let mut idle = None;
    if request.op == "probe" || matches!(&result, Err(e) if e.code.starts_with("helper_")) {
        let mut worker = worker;
        terminate(&mut worker.child)?;
    } else {
        idle = Some(SessionWorker {
            idle_since: Instant::now(),
            ..worker
        });
    }
    let result = (|| -> Result<Value> {
        let value = result?;
        if request.op == "attach" {
            let window: Window = decode(value)?;
            let attach: Attach = decode(request.payload.clone())?;
            *counter += 1;
            let id = format!("session-{}-{counter}", now_ms());
            let run_id = request
                .run_id
                .clone()
                .ok_or_else(|| error("run_required", "Missing run ID"))?;
            let screen_delta = attach
                .capabilities
                .iter()
                .any(|cap| cap == CAPABILITY_SCREEN_DELTA);
            sessions.insert(
                id.clone(),
                Session {
                    run_id,
                    epoch: 1,
                    mode: attach.mode,
                    paused: false,
                    window: window.clone(),
                    observation: None,
                    input_stamp: None,
                    visual_targets: HashMap::new(),
                    read_only_targets: attach.read_only_targets,
                    protected_regions: attach.protected_regions,
                    sandbox: attach.sandbox,
                    approvals: HashMap::new(),
                    actions: HashMap::new(),
                    pending: None,
                    worker: idle.take(),
                    screen_delta,
                    delta_state: if screen_delta {
                        Some(RegionDelta::new())
                    } else {
                        None
                    },
                    overlay: None,
                    ax_watcher: None,
                    ax_debounce: AxDebounceState::default(),
                    ax_capture_deferred: false,
                },
            );
            let surface = Surface::from(window.clone());
            let mut reply = json!({"session_id":id,"epoch":1,"surface":surface,"window":window,"mode":attach.mode});
            if screen_delta {
                reply["capabilities"] = json!([CAPABILITY_SCREEN_DELTA]);
            }
            return Ok(reply);
        }
        if let Some(id) = &request.session_id {
            let session = sessions
                .get_mut(id)
                .ok_or_else(|| error("session_missing", "Session was detached"))?;
            if request.epoch != Some(session.epoch) {
                return Err(error(
                    "stale_epoch",
                    "Native response belongs to an old control epoch",
                ));
            }
            if request.op == "focus" {
                let window: Window = decode(value)?;
                session.window = window.clone();
                let surface = Surface::from(window.clone());
                return Ok(json!({"surface": surface, "window": window, "epoch": session.epoch}));
            }
            if request.op == "resolve_target" {
                let target: ResolvedTarget = decode(value.clone())?;
                let ResolvedTarget::Visual { visual } = target else {
                    return Err(error(
                        "invalid_target",
                        "Visual helper returned a semantic target",
                    ));
                };
                let selector: Selector = decode(
                    request
                        .payload
                        .get("selector")
                        .cloned()
                        .ok_or_else(|| error("invalid_request", "Selector required"))?,
                )?;
                let anchor = selector
                    .visual
                    .ok_or_else(|| error("invalid_request", "Visual anchor required"))?;
                let observed_id = request
                    .payload
                    .get("observation_id")
                    .and_then(Value::as_str)
                    .ok_or_else(|| error("invalid_request", "Observation identity required"))?;
                observation(session, observed_id)?;
                return cache_visual_target(session, visual, anchor, counter);
            }
            if request.op == "observe" {
                let mut observation: Observation = decode(value)?;
                // Platform helpers skip these already. A value that got past one
                // still stops here, before it can leave the broker.
                for node in observation.nodes.iter_mut().filter(|n| n.secure) {
                    node.value = None;
                }
                if observation.unchanged {
                    adopt_previous_pixels(session, &mut observation)?;
                }
                let payload: ObservePayload = decode_or_default(request.payload.clone())?;
                // A request without pixels names no base and changes no frame.
                if payload.mode.is_bracketed()
                    && let Some(delta) = &mut session.delta_state
                {
                    delta.expect_baseline(payload.delta_base.as_deref());
                }
                *counter += 1;
                observation.observation_id = format!("observation-{}-{counter}", now_ms());
                observation.epoch = session.epoch;
                observation
                    .timings
                    .get_or_insert_with(Default::default)
                    .worker_spawn_ms = Some(operation.worker_spawn_ms);
                // Keep one bounded raw frame only in memory for supervised visual
                // matching. Observation replacement/control transfer drops it.
                return cache_observation(session, observation);
            }
            if matches!(request.op.as_str(), "act" | "human_act") {
                // The helper answered after native work, so an answer that
                // cannot be read says nothing about whether input was sent.
                let mut receipt: Receipt = decode(value).map_err(DesktopError::uncertain)?;
                if let Some(readback) = &mut receipt.readback
                    && readback.target_secure
                {
                    readback.target_value = None;
                    readback.previous_value = None;
                }
                if let Some(stamp) = receipt.input_stamp.take() {
                    session.input_stamp = Some(stamp);
                }
                receipt
                    .timings
                    .get_or_insert_with(Default::default)
                    .worker_spawn_ms = Some(operation.worker_spawn_ms);
                return serde_json::to_value(&receipt)
                    .map_err(|e| DesktopError::new("serialization", e.to_string()));
            }
        }
        Ok(value)
    })();
    let response = match result {
        Ok(value) => Response::success(request.id.clone(), value),
        Err(mut e) => {
            if matches!(request.op.as_str(), "act" | "human_act") && e.code.starts_with("helper_") {
                e.delivery = Delivery::Unknown;
            }
            Response::failure(request.id.clone(), e)
        }
    };
    if let Some(id) = &request.session_id
        && let Some(session) = sessions.get_mut(id)
    {
        session.pending = None;
        // A person holds the controls while paused; nothing native stays warm.
        if !session.paused {
            session.worker = idle.take();
        }
        suspend_external_interaction(session, &response);
        if matches!(request.op.as_str(), "act" | "human_act") {
            session.observation = None;
            session.visual_targets.clear();
            session.approvals.clear();
            if let Some(delta) = &mut session.delta_state {
                delta.reset();
            }
            if let (Some(binding), Ok(action)) = (action_binding, decode::<Action>(request.payload))
            {
                session.actions.insert(
                    (action.action_id, action.recovery_scope),
                    (binding, response.clone()),
                );
            }
        }
    }
    drop(idle);
    release_idle_lease(lease, sessions, pending);
    output(response)
}

fn input_lease() -> Result<std::fs::File> {
    let home_key = if cfg!(windows) {
        "LOCALAPPDATA"
    } else {
        "HOME"
    };
    let profile = std::env::var_os(home_key)
        .ok_or_else(|| error("input_lease", "User profile directory is unavailable"))?;
    let dir = std::path::PathBuf::from(profile).join(if cfg!(windows) {
        "Manvi/native"
    } else {
        ".cache/manvi/native"
    });
    let mut builder = std::fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::DirBuilderExt;
        builder.mode(0o700);
    }
    builder
        .create(&dir)
        .map_err(|e| DesktopError::new("input_lease", e.to_string()))?;
    let mut options = std::fs::OpenOptions::new();
    options.read(true).write(true).create(true).truncate(false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let file = options
        .open(dir.join("desktop.lock"))
        .map_err(|e| DesktopError::new("input_lease", e.to_string()))?;
    file.try_lock().map_err(|e| {
        DesktopError::new(
            "input_owned",
            format!("Cannot acquire the account desktop input lease: {e}"),
        )
    })?;
    Ok(file)
}

fn release_idle_lease(
    lease: &mut Option<std::fs::File>,
    sessions: &HashMap<String, Session>,
    pending: &HashMap<String, Pending>,
) {
    if sessions.is_empty() && pending.values().all(|p| p.request.op == "probe") {
        *lease = None;
    }
}

fn start_ax_capture(
    session_id: &str,
    session: &Session,
    capture_id: String,
    tx: mpsc::SyncSender<Event>,
    lease: Option<&std::fs::File>,
) -> Result<AxPending> {
    if lease.is_none() {
        return Err(error(
            "input_lease",
            "Background AX capture requires an input lease",
        ));
    }
    let worker_request = WorkerRequest {
        op: "observe".into(),
        broker_pid: Some(std::process::id()),
        window: Some(session.window.clone()),
        protected_regions: session.protected_regions.clone(),
        mode: session.mode,
        observe_mode: ObservationMode::Semantic,
        ..WorkerRequest::default()
    };
    let mut bytes = serde_json::to_vec(&worker_request)
        .map_err(|e| DesktopError::new("serialization", e.to_string()))?;
    bytes.push(b'\n');
    let mut worker = spawn_worker_mode(tx, lease, true)?;
    worker.send(capture_id, bytes)?;
    Ok(AxPending {
        worker,
        session_id: session_id.to_string(),
        epoch: session.epoch,
        started: Instant::now(),
        deadline: HELPER_TIMEOUT,
    })
}

fn prepare_pushed_observation(
    mut observation: Observation,
    session_id: &str,
    epoch: u64,
    counter: &mut u64,
) -> ObservationEvent {
    // Strip screenshots, hardware admission stamps, and any secure field values
    // before pushing unsolicited snapshots across IPC.
    observation.screenshot = None;
    observation.input_stamp = None;
    observation.mode = ObservationMode::Semantic;
    for node in observation.nodes.iter_mut().filter(|n| n.secure) {
        node.value = None;
    }
    *counter += 1;
    observation.observation_id = format!("ax-observation-{}-{counter}", now_ms());
    observation.epoch = epoch;
    ObservationEvent::ax_observation(session_id, epoch, observation)
}

fn next_poll_timeout(sessions: &HashMap<String, Session>, now: Instant) -> Duration {
    let default = Duration::from_millis(20);
    sessions
        .values()
        .filter(|s| s.ax_watcher.is_some() && !s.paused)
        .filter_map(|s| s.ax_debounce.deadline())
        .map(|deadline| deadline.saturating_duration_since(now))
        .min()
        .map_or(default, |d| d.min(default))
}

fn cancel_session_ax_captures(ax_pending: &mut HashMap<String, AxPending>, session_id: &str) {
    let matching: Vec<String> = ax_pending
        .iter()
        .filter(|(_, p)| p.session_id == session_id)
        .map(|(id, _)| id.clone())
        .collect();
    for id in matching {
        if let Some(mut op) = ax_pending.remove(&id) {
            let _ = terminate(&mut op.worker.child);
        }
    }
}

fn serve() -> Result<()> {
    let mut input_lease = None;
    let (tx, rx) = mpsc::sync_channel(32);
    let input_tx = tx.clone();
    thread::spawn(move || {
        let mut reader = BufReader::new(io::stdin());
        loop {
            match read_bounded(&mut reader, MAX_REQUEST_BYTES) {
                Ok(Some(bytes)) => {
                    let event = match serde_json::from_slice(&bytes) {
                        Ok(request) => Event::Request(request),
                        Err(e) => Event::Invalid(DesktopError::new("invalid_json", e.to_string())),
                    };
                    if input_tx.send(event).is_err() {
                        break;
                    }
                }
                Ok(None) => {
                    let _closed = input_tx.send(Event::Eof);
                    break;
                }
                Err(e) => {
                    let _closed = input_tx.send(Event::Invalid(DesktopError::new(
                        "request_limit",
                        e.to_string(),
                    )));
                    let _closed = input_tx.send(Event::Eof);
                    break;
                }
            }
        }
    });
    let mut sessions = HashMap::new();
    let mut pending: HashMap<String, Pending> = HashMap::new();
    let mut ax_pending: HashMap<String, AxPending> = HashMap::new();
    let mut push_queue = BoundedPushQueue::new(AX_PUSH_QUEUE_CAPACITY);
    let mut ids = HashSet::new();
    let mut counter = 0;
    loop {
        let wait = next_poll_timeout(&sessions, Instant::now());
        match rx.recv_timeout(wait) {
            Ok(Event::Request(request)) => {
                if ids.len() >= 100_000 {
                    output(Response::failure(
                        request.id,
                        error(
                            "request_limit",
                            "Broker request history limit reached; restart broker",
                        ),
                    ))?;
                    continue;
                }
                if !ids.insert(request.id.clone()) {
                    output(Response::failure(
                        request.id,
                        error("duplicate_request", "Request ID was already used"),
                    ))?;
                    continue;
                }
                if matches!(request.op.as_str(), "pause" | "detach" | "unsubscribe_ax")
                    && let Some(sid) = request.session_id.as_deref()
                {
                    cancel_session_ax_captures(&mut ax_pending, sid);
                }
                let result = dispatch(
                    &request,
                    &mut sessions,
                    &mut pending,
                    &tx,
                    &mut counter,
                    &mut input_lease,
                );
                release_idle_lease(&mut input_lease, &sessions, &pending);
                match result {
                    Ok(Some(value)) => output(Response::success(request.id, value))?,
                    Ok(None) => {}
                    Err(e) => output(Response::failure(request.id, e))?,
                }
            }
            Ok(Event::Done(id, result)) => {
                if let Some(operation) = pending.remove(&id) {
                    completed(
                        operation,
                        result,
                        &mut sessions,
                        &mut counter,
                        &mut input_lease,
                        &pending,
                    )?;
                }
            }
            // The drain below takes the queued events on every turn.
            Ok(Event::AxReady) => {}
            Ok(Event::AxCaptureDone(id, result)) => {
                if let Some(mut op) = ax_pending.remove(&id) {
                    let _ = terminate(&mut op.worker.child);
                    if let Ok(value) = result
                        && let Some(session) = sessions.get(&op.session_id)
                        && session.ax_watcher.is_some()
                        && !session.paused
                        && session.epoch == op.epoch
                        && let Ok(observation) = decode::<Observation>(value)
                    {
                        let event = prepare_pushed_observation(
                            observation,
                            &op.session_id,
                            op.epoch,
                            &mut counter,
                        );
                        push_queue.push_drop_oldest(event);
                    }
                }
            }
            Ok(Event::Invalid(e)) => output(Response::failure("invalid", e))?,
            Ok(Event::Eof) => {
                pending.clear();
                ax_pending.clear();
                sessions.clear();
                break;
            }
            Err(mpsc::RecvTimeoutError::Timeout) => {}
            Err(mpsc::RecvTimeoutError::Disconnected) => break,
        }
        drain_ax_events(&mut sessions)?;

        // Trigger settled debounced AX semantic captures without competing with
        // foreground act/observe operations.
        let now = Instant::now();
        let ready_sessions: Vec<String> = sessions
            .iter_mut()
            .filter_map(|(sid, session)| {
                if session.ax_watcher.is_none() || session.paused {
                    return None;
                }
                let fired = session.ax_debounce.take_ready(now);
                if fired {
                    session.ax_capture_deferred = true;
                }
                if session.ax_capture_deferred
                    && session.pending.is_none()
                    && !ax_pending.values().any(|p| p.session_id == *sid)
                {
                    Some(sid.clone())
                } else {
                    None
                }
            })
            .collect();
        for sid in ready_sessions {
            if pending.len() + ax_pending.len() >= MAX_HELPERS {
                break;
            }
            if let Some(session) = sessions.get_mut(&sid) {
                counter += 1;
                let capture_id = format!("ax-capture-{counter}");
                if let Ok(op) = start_ax_capture(
                    &sid,
                    session,
                    capture_id.clone(),
                    tx.clone(),
                    input_lease.as_ref(),
                ) {
                    session.ax_capture_deferred = false;
                    ax_pending.insert(capture_id, op);
                }
            }
        }

        let expired: Vec<_> = pending
            .iter()
            .filter(|(_, p)| p.started.elapsed() > p.deadline)
            .map(|(id, _)| id.clone())
            .collect();
        for id in expired {
            if let Some(mut operation) = pending.remove(&id) {
                let _killed = operation.worker.child.kill();
                completed(
                    operation,
                    Err(error("helper_timeout", "Native helper deadline exceeded")),
                    &mut sessions,
                    &mut counter,
                    &mut input_lease,
                    &pending,
                )?;
            }
        }
        let expired_ax: Vec<_> = ax_pending
            .iter()
            .filter(|(_, p)| p.started.elapsed() > p.deadline)
            .map(|(id, _)| id.clone())
            .collect();
        for id in expired_ax {
            if let Some(mut op) = ax_pending.remove(&id) {
                let _ = terminate(&mut op.worker.child);
            }
        }

        // Flush at most one queued pushed observation per loop turn so RPC
        // replies always take priority and never suffer head-of-line blocking.
        if let Some(event) = push_queue.pop() {
            let _ = output_observation_event(event)?;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use desktop_core::NodeHandle;
    // The lease deliberately crosses exec. Serialize fixture spawns so another
    // concurrent test cannot inherit a lease whose ownership it is not testing.
    use crate::platform::CHILD_FIXTURE_LOCK;
    #[test]
    fn bounds_protocol_frames() {
        assert!(read_bounded(&mut io::Cursor::new(b"12345\n"), 4).is_err());
        assert_eq!(
            read_bounded(&mut io::Cursor::new(b"{}\n"), 4).unwrap(),
            Some(b"{}\n".to_vec())
        );
    }
    #[test]
    fn run_and_epoch_are_mandatory() {
        let mut sessions = HashMap::new();
        sessions.insert(
            "s".into(),
            Session {
                run_id: "r".into(),
                epoch: 2,
                mode: SessionMode::Drive,
                paused: false,
                window: Window {
                    pid: 1,
                    window_id: 1,
                    title: String::new(),
                    process_identity: "p".into(),
                    bounds: Default::default(),
                    foreground: false,
                    scale: 1.,
                },
                observation: None,
                input_stamp: None,
                visual_targets: HashMap::new(),
                read_only_targets: vec![],
                protected_regions: vec![],
                sandbox: None,
                approvals: HashMap::new(),
                actions: HashMap::new(),
                pending: None,
                worker: None,
                screen_delta: false,
                delta_state: None,
                overlay: None,
                ax_watcher: None,
                ax_debounce: AxDebounceState::default(),
                ax_capture_deferred: false,
            },
        );
        let request = Request {
            id: "x".into(),
            op: "observe".into(),
            session_id: Some("s".into()),
            run_id: Some("r".into()),
            epoch: Some(1),
            payload: Value::Null,
        };
        assert!(matches!(context(&mut sessions,&request),Err(e) if e.code=="stale_epoch"));
    }
    fn fixture() -> (HashMap<String, Session>, Request) {
        let window = Window {
            pid: 1,
            window_id: 1,
            title: "Bank".into(),
            process_identity: "process-1".into(),
            bounds: desktop_core::Bounds {
                x: 0.,
                y: 0.,
                width: 100.,
                height: 100.,
            },
            foreground: true,
            scale: 1.,
        };
        let node = desktop_core::Node {
            id: "field".into(),
            role: "text_field".into(),
            name: "Member ID".into(),
            value: Some(String::new()),
            identifier: None,
            parent: None,
            bounds: Some(window.bounds),
            enabled: true,
            editable: true,
            actions: vec!["set_value".into()],
            handle: NodeHandle::os_path(vec![]),
            ..desktop_core::Node::default()
        };
        let observation = Observation {
            observation_id: "observed".into(),
            epoch: 1,
            captured_at_ms: now_ms(),
            tree_at_ms: now_ms(),
            surface: Surface::from(window.clone()),
            nodes: vec![node],
            screenshot: Some(desktop_core::Screenshot {
                mime_type: "image/png".into(),
                base64: String::new(),
                width: 100,
                height: 100,
                delta_rect: None,
            }),
            complete: true,
            pointer_motion: false,
            input_stamp: None,
            truncated_reason: None,
            ..Observation::default()
        };
        let session = Session {
            run_id: "run".into(),
            epoch: 1,
            mode: SessionMode::Drive,
            paused: false,
            window,
            observation: Some(observation),
            input_stamp: None,
            visual_targets: HashMap::new(),
            read_only_targets: vec![],
            protected_regions: vec![],
            sandbox: None,
            approvals: HashMap::new(),
            actions: HashMap::new(),
            pending: None,
            worker: None,
            screen_delta: false,
            delta_state: None,
            overlay: None,
            ax_watcher: None,
            ax_debounce: AxDebounceState::default(),
            ax_capture_deferred: false,
        };
        let request = Request {
            id: "request".into(),
            op: "act".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({"action_id":"action","observation_id":"observed","target_id":"field","kind":"set_value","text":"M-1001","effect":"read"}),
        };
        (HashMap::from([("session".into(), session)]), request)
    }
    fn dispatch_without_helper(
        request: &Request,
        sessions: &mut HashMap<String, Session>,
    ) -> Result<Option<Value>> {
        let (tx, _rx) = mpsc::sync_channel(32);
        dispatch(
            request,
            sessions,
            &mut HashMap::new(),
            &tx,
            &mut 0,
            &mut None,
        )
    }

    fn visual_fixture() -> (HashMap<String, Session>, Request) {
        let (mut sessions, mut request) = fixture();
        let session = sessions.get_mut("session").unwrap();
        let anchor = VisualAnchor {
            png_base64: "fixture".into(),
            sha256: "0".repeat(64),
            width: 8,
            height: 8,
            frame_width: 100,
            frame_height: 100,
            window_width: 100.,
            window_height: 100.,
            scale: 1.,
            search: desktop_core::PixelRect {
                x: 0,
                y: 0,
                width: 100,
                height: 100,
            },
            click: desktop_core::PixelPoint { x: 4, y: 4 },
            scale_tolerance: 0.0,
            max_channel_diff: 0,
            min_similarity: 0.0,
        };
        // This policy fixture represents a matcher result already in the broker
        // cache. PNG decoding/uniqueness have separate core matcher regressions.
        let visual = VisualMatch {
            target_id: "visual-fixture".into(),
            anchor_sha256: anchor.sha256.clone(),
            frame_sha256: "1".repeat(64),
            matched: desktop_core::PixelRect {
                x: 0,
                y: 0,
                width: 8,
                height: 8,
            },
            screen_bounds: desktop_core::Bounds {
                x: 0.,
                y: 0.,
                width: 8.,
                height: 8.,
            },
        };
        session
            .visual_targets
            .insert(visual.target_id.clone(), (visual, anchor));
        session.read_only_targets.push(Selector {
            name: Some("Member ID".into()),
            ..Selector::default()
        });
        request.payload = json!({"action_id":"visual-action","observation_id":"observed","target_id":"visual-fixture","kind":"click","effect":"read"});
        (sessions, request)
    }

    #[test]
    fn private_input_counters_are_cached_but_never_published_or_stored_in_the_public_tree() {
        let (mut sessions, _) = fixture();
        let session = sessions.get_mut("session").unwrap();
        let mut observed = session.observation.clone().unwrap();
        observed.input_stamp = Some(InputStamp::MacosHid { counters: [73; 15] });
        let public = cache_observation(session, observed).unwrap();
        assert!(public.get("input_stamp").is_none());
        assert!(session.observation.as_ref().unwrap().input_stamp.is_none());
        let Some(InputStamp::MacosHid { counters }) = session.input_stamp.as_ref() else {
            panic!("private admission baseline must be retained")
        };
        assert_eq!(counters, &[73; 15]);

        let mut linux_observed = session.observation.clone().unwrap();
        linux_observed.input_stamp = Some(InputStamp::LinuxX11 {
            idle_time_ms: 500,
            sampled_at_ms: 12_345,
            keyboard_idle_ms: Some(500),
            pointer_idle_ms: Some(800),
            active_counts: [0, 0],
        });
        let linux_public = cache_observation(session, linux_observed).unwrap();
        assert!(linux_public.get("input_stamp").is_none());
        assert!(matches!(
            session.input_stamp.as_ref(),
            Some(InputStamp::LinuxX11 {
                idle_time_ms: 500,
                ..
            })
        ));
    }

    #[test]
    fn windows_input_stamp_is_cached_privately_and_omitted_from_public_observation() {
        let (mut sessions, _) = fixture();
        let session = sessions.get_mut("session").unwrap();
        let mut observed = session.observation.clone().unwrap();
        observed.input_stamp = Some(InputStamp::windows_last_input(912_345));
        let public = cache_observation(session, observed).unwrap();
        assert!(public.get("input_stamp").is_none());
        assert!(session.observation.as_ref().unwrap().input_stamp.is_none());
        assert_eq!(
            session.input_stamp,
            Some(InputStamp::windows_last_input(912_345))
        );
    }

    #[test]
    fn hardware_interference_suspends_without_hiding_epoch_change_and_pause_still_fences() {
        let (mut sessions, mut request) = visual_fixture();
        let session = sessions.get_mut("session").unwrap();
        session.input_stamp = Some(InputStamp::MacosHid { counters: [3; 15] });
        session
            .approvals
            .insert("pending-grant".into(), "binding".into());
        let refusal = Response::failure(
            "request",
            DesktopError::new("external_interaction", "reconcile"),
        );
        suspend_external_interaction(session, &refusal);
        assert_eq!(session.epoch, 1);
        assert!(session.paused);
        assert!(session.observation.is_none());
        assert!(session.input_stamp.is_none());
        assert!(session.approvals.is_empty());
        assert!(session.visual_targets.is_empty());
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "human_control"
        );
        request.op = "pause".into();
        request.payload = json!({});
        let paused = dispatch_without_helper(&request, &mut sessions)
            .unwrap()
            .unwrap();
        assert_eq!(paused["epoch"], 2);
        request.op = "resume".into();
        request.epoch = Some(2);
        request.payload = json!({"observation_id":"observed"});
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "stale_observation"
        );
    }

    #[test]
    fn ordinary_native_errors_do_not_claim_external_hardware_interference() {
        let (mut sessions, _) = fixture();
        let session = sessions.get_mut("session").unwrap();
        suspend_external_interaction(
            session,
            &Response::failure("r", DesktopError::new("state_changed", "different form")),
        );
        assert!(!session.paused);
        assert!(session.observation.is_some());
    }

    #[test]
    fn published_visual_target_does_not_leak_private_frame_digest_or_derived_identity() {
        let (mut sessions, _) = visual_fixture();
        let session = sessions.get_mut("session").unwrap();
        let (visual, anchor) = session.visual_targets.remove("visual-fixture").unwrap();
        let raw_digest = visual.frame_sha256.clone();
        let private_id = visual.target_id.clone();
        let mut counter = 70;
        let public = cache_visual_target(session, visual, anchor, &mut counter).unwrap();
        assert!(public["visual"].get("frame_sha256").is_none());
        let id = public["visual"]["target_id"].as_str().unwrap();
        assert_ne!(id, private_id);
        assert!(id.starts_with("visual-"));
        assert!(id.ends_with("-71"));
        assert_eq!(session.visual_targets[id].0.frame_sha256, raw_digest);
        assert_eq!(session.visual_targets[id].0.target_id, id);
        assert!(!public.to_string().contains(&raw_digest));
        let parsed: ResolvedTarget = serde_json::from_value(public).unwrap();
        let ResolvedTarget::Visual { visual } = parsed else {
            panic!("visual target expected")
        };
        assert!(visual.frame_sha256.is_empty());
    }

    #[test]
    fn visual_read_click_requires_approval_and_control_transfer_drops_it() {
        let (mut sessions, mut request) = visual_fixture();
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
        request.op = "approve".into();
        let grant = dispatch_without_helper(&request, &mut sessions)
            .unwrap()
            .unwrap();
        assert!(grant["single_use"].as_bool().unwrap());
        request.op = "pause".into();
        request.payload = json!({});
        dispatch_without_helper(&request, &mut sessions).unwrap();
        assert!(sessions["session"].approvals.is_empty());
        assert!(sessions["session"].visual_targets.is_empty());
        assert!(sessions["session"].observation.is_none());
    }

    #[test]
    fn unnamed_targets_cannot_enter_trusted_read_allowance() {
        let (sessions, _) = visual_fixture();
        let anchor = &sessions["session"].visual_targets["visual-fixture"].1;
        for selector in [
            json!({"visual": anchor}),
            // A place in the tree or in another backend does not say what a control does.
            json!({"native_path": [0, 1]}),
            json!({"backend": {"kind": "dom", "locator": "#go"}}),
        ] {
            let request = Request {
                id: "attach".into(),
                op: "attach".into(),
                session_id: None,
                run_id: Some("run".into()),
                epoch: None,
                payload: json!({"pid":42,"read_only_targets":[selector]}),
            };
            assert_eq!(
                dispatch_without_helper(&request, &mut HashMap::new())
                    .unwrap_err()
                    .code,
                "invalid_policy"
            );
        }
    }
    #[test]
    fn read_effect_cannot_bypass_form_input_policy() {
        let (mut sessions, request) = fixture();
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
    }
    #[test]
    fn modified_approval_is_consumed_and_cannot_be_reused() {
        let (mut sessions, mut request) = fixture();
        request.op = "approve".into();
        let grant = dispatch_without_helper(&request, &mut sessions)
            .unwrap()
            .unwrap();
        request.op = "act".into();
        request.payload["approval_id"] = grant["approval_id"].clone();
        request.payload["text"] = json!("M-9999");
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
        request.payload["text"] = json!("M-1001");
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
        assert!(sessions["session"].approvals.is_empty());
    }
    #[test]
    fn pause_fences_old_epoch_observation_and_approval() {
        let (mut sessions, mut request) = fixture();
        request.op = "approve".into();
        dispatch_without_helper(&request, &mut sessions).unwrap();
        request.op = "pause".into();
        request.payload = json!({});
        let pause = dispatch_without_helper(&request, &mut sessions)
            .unwrap()
            .unwrap();
        assert_eq!(pause["epoch"], 2);
        assert!(sessions["session"].observation.is_none());
        assert!(sessions["session"].approvals.is_empty());
        request.op = "observe".into();
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "stale_epoch"
        );
        request.epoch = Some(2);
        request.op = "resume".into();
        request.payload = json!({"observation_id":"observed"});
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "stale_observation"
        );
    }
    #[test]
    fn human_and_automation_ownership_are_mutually_exclusive() {
        let (mut sessions, mut request) = fixture();
        request.op = "human_act".into();
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "automation_control"
        );
        sessions.get_mut("session").unwrap().paused = true;
        request.op = "act".into();
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "human_control"
        );
    }
    #[test]
    fn no_action_or_approval_from_truncated_or_expired_observation() {
        let (mut sessions, mut request) = fixture();
        request.op = "approve".into();
        sessions
            .get_mut("session")
            .unwrap()
            .observation
            .as_mut()
            .unwrap()
            .complete = false;
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "observation_incomplete"
        );
        sessions
            .get_mut("session")
            .unwrap()
            .observation
            .as_mut()
            .unwrap()
            .complete = true;
        sessions
            .get_mut("session")
            .unwrap()
            .observation
            .as_mut()
            .unwrap()
            .captured_at_ms = now_ms() - OBSERVATION_TTL_MS - 1;
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "stale_observation"
        );
    }
    #[test]
    fn action_id_reuse_after_control_transfer_is_rejected() {
        let (mut sessions, request) = fixture();
        sessions.get_mut("session").unwrap().actions.insert(
            ("action".into(), None),
            (
                "different-binding".into(),
                Response::failure("old", error("cancelled", "cancelled").uncertain()),
            ),
        );
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "action_id_conflict"
        );
    }
    #[test]
    fn recovery_scope_partitions_recovery_and_step_action_namespaces() {
        let (mut sessions, mut request) = fixture();
        // Record a completed recovery action with recovery_scope = Some("dismiss_overlay:1").
        sessions.get_mut("session").unwrap().actions.insert(
            ("action".into(), Some("dismiss_overlay:1".into())),
            (
                "recovery-1-binding".into(),
                Response::success("old-rec-1", json!({"action_id":"action","delivery":"sent"})),
            ),
        );
        // Step action with the same action_id and empty recovery_scope must not hit action_id_conflict.
        // In fixture(), the target requires approval, so passing dedup reaches approval_required.
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
        // A second recovery on the same step with a distinct recovery count must also not conflict.
        request.payload["recovery_scope"] = json!("dismiss_overlay:2");
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
        // Reusing the same (action_id, recovery_scope) with a different binding is still rejected.
        request.payload["recovery_scope"] = json!("dismiss_overlay:1");
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "action_id_conflict"
        );
        // Replaying the exact same (action_id, recovery_scope) with matching binding deduplicates.
        let action: Action = decode(request.payload.clone()).unwrap();
        let exact_binding = action.binding("session", "run", 1).unwrap();
        sessions.get_mut("session").unwrap().actions.insert(
            ("action".into(), Some("dismiss_overlay:1".into())),
            (
                exact_binding,
                Response::success("old-rec-1", json!({"action_id":"action","delivery":"sent"})),
            ),
        );
        assert!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap()
                .is_none()
        );
    }
    #[test]
    fn helper_fixture_blocks_until_parent_closes_pipe() {
        if std::env::var_os("MANVI_TEST_BLOCK_HELPER").is_none() {
            return;
        }
        let mut data = Vec::new();
        std::io::Read::read_to_end(&mut io::stdin(), &mut data).unwrap();
    }
    #[test]
    fn pause_interrupts_blocked_helper_and_journals_uncertainty() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let (mut sessions, mut pause) = fixture();
        let child = Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "broker::tests::helper_fixture_blocks_until_parent_closes_pipe",
            ])
            .env("MANVI_TEST_BLOCK_HELPER", "1")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .spawn()
            .unwrap();
        let mut pending = HashMap::from([(
            "inflight".into(),
            Pending {
                worker: SessionWorker::from_blocked_child(SupervisedChild::new(child).unwrap()),
                request: pause.clone(),
                started: Instant::now(),
                deadline: HELPER_TIMEOUT,
                worker_spawn_ms: 0,
                action_binding: Some("cancelled-binding".into()),
            },
        )]);
        sessions.get_mut("session").unwrap().pending = Some("inflight".into());
        pause.op = "pause".into();
        pause.payload = json!({});
        let (tx, _rx) = mpsc::sync_channel(32);
        let start = Instant::now();
        let response = dispatch(&pause, &mut sessions, &mut pending, &tx, &mut 0, &mut None)
            .unwrap()
            .unwrap();
        assert!(start.elapsed() < Duration::from_secs(1));
        assert_eq!(response["uncertain_delivery"], true);
        assert!(pending.is_empty());
        assert_eq!(
            sessions["session"].actions[&("action".into(), None)]
                .1
                .error
                .as_ref()
                .unwrap()
                .delivery,
            Delivery::Unknown
        );
    }
    #[test]
    fn dropping_supervised_child_terminates_blocked_native_work() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let child = Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "broker::tests::helper_fixture_blocks_until_parent_closes_pipe",
            ])
            .env("MANVI_TEST_BLOCK_HELPER", "1")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .spawn()
            .unwrap();
        let started = Instant::now();
        drop(SupervisedChild::new(child).unwrap());
        assert!(started.elapsed() < Duration::from_secs(1));
    }
    #[cfg(unix)]
    #[test]
    fn orphan_supervisor_identity_is_rejected() {
        assert_eq!(watch_parent(u32::MAX).unwrap_err().code, "parent_missing");
    }
    #[cfg(unix)]
    #[test]
    fn diagnostic_helper_does_not_hold_attached_session_lease() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let path = std::env::temp_dir().join(format!(
            "manvi-probe-lease-{}-{}",
            std::process::id(),
            now_ms()
        ));
        let lease = std::fs::File::create_new(&path).unwrap();
        lease.try_lock().unwrap();
        let mut command = Command::new(std::env::current_exe().unwrap());
        command
            .args([
                "--exact",
                "broker::tests::helper_fixture_blocks_until_parent_closes_pipe",
            ])
            .env("MANVI_TEST_BLOCK_HELPER", "1")
            .stdin(Stdio::piped())
            .stdout(Stdio::null());
        inherit_lease(&mut command, None);
        let child = SupervisedChild::new(command.spawn().unwrap()).unwrap();
        drop(lease);
        let other = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        // spawn returns once exec closes its status pipe, which can be a moment
        // before exec closes the lease. The helper blocks until it is dropped, so
        // one that had inherited the lease would hold it for the whole wait.
        let deadline = Instant::now() + Duration::from_secs(2);
        while let Err(e) = other.try_lock() {
            assert!(Instant::now() < deadline, "helper holds the lease: {e}");
            thread::sleep(Duration::from_millis(5));
        }
        drop(child);
        drop(other);
        std::fs::remove_file(path).unwrap();
    }
    #[test]
    fn final_detach_releases_lease_but_paused_session_retains_it() {
        let path = std::env::temp_dir().join(format!(
            "manvi-session-lease-{}-{}",
            std::process::id(),
            now_ms()
        ));
        let mut lease = Some(std::fs::File::create_new(&path).unwrap());
        let (mut sessions, mut request) = fixture();
        request.op = "pause".into();
        request.payload = json!({});
        dispatch_without_helper(&request, &mut sessions).unwrap();
        release_idle_lease(&mut lease, &sessions, &HashMap::new());
        assert!(lease.is_some());
        request.op = "detach".into();
        request.epoch = Some(2);
        dispatch_without_helper(&request, &mut sessions).unwrap();
        release_idle_lease(&mut lease, &sessions, &HashMap::new());
        assert!(lease.is_none());
        std::fs::remove_file(path).unwrap();
    }

    impl SessionWorker {
        fn from_blocked_child(child: SupervisedChild) -> Self {
            let (req_tx, _) = mpsc::sync_channel(1);
            Self {
                req_tx,
                child,
                idle_since: Instant::now(),
            }
        }
    }
    fn spawn_blocked_helper() -> SessionWorker {
        let child = Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "broker::tests::helper_fixture_blocks_until_parent_closes_pipe",
            ])
            .env("MANVI_TEST_BLOCK_HELPER", "1")
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .spawn()
            .unwrap();
        SessionWorker::from_blocked_child(SupervisedChild::new(child).unwrap())
    }

    #[test]
    fn cancel_terminates_readonly_observe_preserves_epoch_rejects_act_and_is_idempotent() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let (mut sessions, mut act_req) = fixture();
        sessions.get_mut("session").unwrap().paused = true;

        // 1. Running observe worker (even when pending is at MAX_HELPERS) is terminated,
        //    session.pending is cleared, and epoch/paused/observation stay unchanged.
        let observe_req = Request {
            id: "obs-1".into(),
            op: "observe".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        let mut pending = HashMap::from([(
            "obs-1".into(),
            Pending {
                worker: spawn_blocked_helper(),
                request: observe_req,
                started: Instant::now(),
                deadline: HELPER_TIMEOUT,
                worker_spawn_ms: 0,
                action_binding: None,
            },
        )]);
        // Fill remaining MAX_HELPERS slots with probe helpers to verify cancel bypasses MAX_HELPERS.
        for i in 1..MAX_HELPERS {
            let probe_id = format!("probe-{i}");
            pending.insert(
                probe_id.clone(),
                Pending {
                    worker: spawn_blocked_helper(),
                    request: Request {
                        id: probe_id,
                        op: "probe".into(),
                        session_id: None,
                        run_id: None,
                        epoch: None,
                        payload: json!({}),
                    },
                    started: Instant::now(),
                    deadline: HELPER_TIMEOUT,
                    worker_spawn_ms: 0,
                    action_binding: None,
                },
            );
        }
        assert_eq!(pending.len(), MAX_HELPERS);
        sessions.get_mut("session").unwrap().pending = Some("obs-1".into());

        let (tx, _rx) = mpsc::sync_channel(32);

        // Stale epoch is rejected before touching the running observe helper.
        let stale_cancel = Request {
            id: "cancel-stale".into(),
            op: "cancel".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(99),
            payload: json!({"request_id": "obs-1"}),
        };
        assert_eq!(
            dispatch(
                &stale_cancel,
                &mut sessions,
                &mut pending,
                &tx,
                &mut 0,
                &mut None,
            )
            .unwrap_err()
            .code,
            "stale_epoch"
        );
        assert!(pending.contains_key("obs-1"));
        assert_eq!(sessions["session"].pending.as_deref(), Some("obs-1"));

        // Valid cancel terminates observe within 1s, clears session.pending, preserves epoch/paused/observation.
        let cancel_observe = Request {
            id: "cancel-obs-1".into(),
            op: "cancel".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({"request_id": "obs-1"}),
        };
        let started = Instant::now();
        let resp = dispatch(
            &cancel_observe,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert!(started.elapsed() < Duration::from_secs(1));
        assert_eq!(resp["cancelled"], true);
        assert_eq!(resp["request_id"], "obs-1");
        assert!(!pending.contains_key("obs-1"));
        assert!(sessions["session"].pending.is_none());
        assert_eq!(sessions["session"].epoch, 1);
        assert!(sessions["session"].paused);
        assert!(sessions["session"].observation.is_some());

        // 2. Cancelling an already finished/absent request_id succeeds idempotently.
        let cancel_again = Request {
            id: "cancel-obs-1-again".into(),
            op: "cancel".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({"request_id": "obs-1"}),
        };
        let idem = dispatch(
            &cancel_again,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(idem["cancelled"], false);
        assert_eq!(idem["request_id"], "obs-1");

        // 3. Cancelling a non-session-scoped probe helper succeeds.
        let cancel_probe = Request {
            id: "cancel-probe-1".into(),
            op: "cancel".into(),
            session_id: None,
            run_id: None,
            epoch: None,
            payload: json!({"request_id": "probe-1"}),
        };
        let probe_resp = dispatch(
            &cancel_probe,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(probe_resp["cancelled"], true);
        assert!(!pending.contains_key("probe-1"));

        // 4. Cancelling a mutative act helper is rejected and leaves it pending.
        act_req.id = "act-1".into();
        pending.insert(
            "act-1".into(),
            Pending {
                worker: spawn_blocked_helper(),
                request: act_req,
                started: Instant::now(),
                deadline: HELPER_TIMEOUT,
                worker_spawn_ms: 0,
                action_binding: Some("binding".into()),
            },
        );
        sessions.get_mut("session").unwrap().pending = Some("act-1".into());
        let cancel_act = Request {
            id: "cancel-act-1".into(),
            op: "cancel".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({"request_id": "act-1"}),
        };
        assert_eq!(
            dispatch(
                &cancel_act,
                &mut sessions,
                &mut pending,
                &tx,
                &mut 0,
                &mut None,
            )
            .unwrap_err()
            .code,
            "cancel_unsupported"
        );
        assert!(pending.contains_key("act-1"));
        assert_eq!(sessions["session"].pending.as_deref(), Some("act-1"));

        // Clean up remaining helper processes.
        pending.clear();
    }

    fn test_png_base64(
        width: u32,
        height: u32,
        fill: [u8; 3],
        patch: Option<([u32; 4], [u8; 3])>,
    ) -> String {
        use base64::{Engine, engine::general_purpose::STANDARD};
        let mut img = image::RgbImage::from_pixel(width, height, image::Rgb(fill));
        if let Some(([x0, y0, w, h], color)) = patch {
            for y in y0..(y0 + h) {
                for x in x0..(x0 + w) {
                    img.put_pixel(x, y, image::Rgb(color));
                }
            }
        }
        let png = crate::region_delta::encode_rgb_png(&img).unwrap();
        STANDARD.encode(png)
    }

    #[test]
    fn screen_delta_cache_observation_emits_keyframe_unchanged_region_and_heartbeat() {
        let (mut sessions, _) = fixture();
        let session = sessions.get_mut("session").unwrap();
        session.screen_delta = true;
        session.delta_state = Some(RegionDelta::new());

        let base_png = test_png_base64(64, 64, [20, 30, 40], None);
        let mut obs = session.observation.clone().unwrap();
        let shot = obs.screenshot.as_mut().unwrap();
        shot.width = 64;
        shot.height = 64;
        shot.base64 = base_png.clone();
        obs.captured_at_ms = 1_000;

        // 1. Keyframe
        let wire1: Observation =
            serde_json::from_value(cache_observation(session, obs.clone()).unwrap()).unwrap();
        assert_eq!(wire1.changed_rect, Some(vec![0, 0, 64, 64]));
        assert_eq!(wire1.verified_t, Some(1_000));
        assert!(!wire1.heartbeat);
        assert!(wire1.pixels().unwrap().delta_rect.is_none());

        // 2. Unchanged -> empty base64 on wire, full screenshot retained in broker memory.
        obs.captured_at_ms = 1_400;
        let wire2: Observation =
            serde_json::from_value(cache_observation(session, obs.clone()).unwrap()).unwrap();
        assert_eq!(wire2.changed_rect, Some(vec![]));
        assert_eq!(wire2.verified_t, Some(1_400));
        assert!(!wire2.heartbeat);
        assert!(wire2.pixels().is_none());
        assert!(session.observation.as_ref().unwrap().pixels().is_some());

        // 3. Small region change -> cropped payload with delta_rect.
        obs.screenshot.as_mut().unwrap().base64 = test_png_base64(
            64,
            64,
            [20, 30, 40],
            Some(([8, 12, 10, 10], [200, 210, 220])),
        );
        obs.captured_at_ms = 1_600;
        let wire3: Observation =
            serde_json::from_value(cache_observation(session, obs.clone()).unwrap()).unwrap();
        assert_eq!(wire3.changed_rect, Some(vec![8, 12, 10, 10]));
        assert_eq!(wire3.pixels().unwrap().delta_rect, Some([8, 12, 10, 10]));
        assert_eq!(wire3.verified_t, Some(1_600));
        assert!(!wire3.heartbeat);

        // 4. Heartbeat after 1s unchanged -> full PNG with changed_rect: [] and heartbeat: true.
        obs.captured_at_ms = 2_600;
        let wire4: Observation =
            serde_json::from_value(cache_observation(session, obs).unwrap()).unwrap();
        assert_eq!(wire4.changed_rect, Some(vec![]));
        assert!(wire4.pixels().unwrap().delta_rect.is_none());
        assert_eq!(wire4.verified_t, Some(2_600));
        assert!(wire4.heartbeat);
    }

    #[test]
    fn legacy_session_without_screen_delta_omits_delta_fields() {
        let (mut sessions, _) = fixture();
        let session = sessions.get_mut("session").unwrap();
        let mut obs = session.observation.clone().unwrap();
        let shot = obs.screenshot.as_mut().unwrap();
        shot.width = 32;
        shot.height = 32;
        shot.base64 = test_png_base64(32, 32, [50, 50, 50], None);
        let val = cache_observation(session, obs).unwrap();
        assert!(val.get("changed_rect").is_none());
        assert!(val.get("verified_t").is_none());
        assert!(val.get("heartbeat").is_none());
        assert!(val["screenshot"].get("delta_rect").is_none());
        assert!(val["window"]["pid"].is_u64());
        assert_eq!(val["window"]["pid"], val["surface"]["pid"]);
    }

    #[test]
    fn a_delta_only_follows_a_frame_the_client_says_it_holds() {
        let (mut sessions, _) = fixture();
        let session = sessions.get_mut("session").unwrap();
        let mut delta = RegionDelta::new();
        let mut obs = session.observation.clone().unwrap();
        obs.screenshot.as_mut().unwrap().base64 = test_png_base64(16, 16, [9, 9, 9], None);
        obs.observation_id = "first".into();
        delta.encode_observation(&obs, 1_000).unwrap();
        for (base, full) in [
            (Some("first"), false),
            (Some("other"), true),
            (Some("first"), false),
            (None, true),
        ] {
            delta.expect_baseline(base);
            let wire = delta.encode_observation(&obs, 1_100).unwrap();
            assert_eq!(wire.pixels().is_some(), full, "base {base:?}");
        }
        // Without pixels nothing is claimed, and the next frame is whole again.
        let blind = Observation {
            screenshot: None,
            ..obs.clone()
        };
        let wire = delta.encode_observation(&blind, 1_200).unwrap();
        assert!(wire.changed_rect.is_none() && wire.verified_t.is_none());
        let wire = delta.encode_observation(&obs, 1_300).unwrap();
        assert!(wire.pixels().is_some());
    }

    #[test]
    fn a_semantic_observation_leaves_the_delta_baseline_alone() {
        let mut rig = Rig::new("delta-baseline");
        let session = rig.attach();
        let mut obs = Observation {
            observation_id: "held".into(),
            screenshot: Some(desktop_core::Screenshot {
                mime_type: "image/png".into(),
                base64: test_png_base64(16, 16, [9, 9, 9], None),
                width: 16,
                height: 16,
                delta_rect: None,
            }),
            ..Observation::default()
        };
        let mut delta = RegionDelta::new();
        delta.encode_observation(&obs, 1_000).unwrap();
        let state = rig.sessions.get_mut(&session).unwrap();
        state.screen_delta = true;
        state.delta_state = Some(delta);
        // Clients name no base when they ask for no pixels.
        rig.observe(&session, json!({"mode": "semantic"}));
        let state = rig.sessions.get_mut(&session).unwrap();
        let delta = state.delta_state.as_mut().unwrap();
        delta.expect_baseline(Some("held"));
        obs.observation_id = "next".into();
        let wire = delta.encode_observation(&obs, 1_100).unwrap();
        assert!(wire.pixels().is_none(), "the client still holds this frame");
    }

    #[cfg(unix)]
    #[test]
    fn secure_values_a_helper_reported_stop_in_the_broker() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let answered = |op: &str, answer: Value, sessions: &mut HashMap<String, Session>| {
            let (_, mut request) = fixture();
            request.op = op.into();
            if op == "observe" {
                request.payload = Value::Null;
            }
            let (tx, _rx) = mpsc::sync_channel(1);
            let mut command = Command::new("sleep");
            command.arg("30");
            completed(
                Pending {
                    worker: SessionWorker::spawn(command, tx, None).unwrap(),
                    request,
                    started: Instant::now(),
                    deadline: Duration::from_secs(5),
                    worker_spawn_ms: 0,
                    action_binding: Some("binding".into()),
                },
                Ok(answer),
                sessions,
                &mut 0,
                &mut None,
                &HashMap::new(),
            )
            .unwrap();
        };
        let (mut sessions, _) = fixture();
        let mut observed = sessions["session"].observation.clone().unwrap();
        observed.nodes[0].secure = true;
        observed.nodes[0].value = Some("hunter2".into());
        answered("observe", json!(observed), &mut sessions);
        let kept = sessions["session"].observation.as_ref().unwrap();
        assert_ne!(kept.observation_id, "observed");
        assert_eq!(kept.nodes[0].value, None);

        let receipt = json!({
            "action_id": "a", "delivery": "sent", "dispatched_at_ms": 1, "verified": false,
            "readback": {
                "observed": true, "changed": true, "target_secure": true,
                "target_value": "hunter2", "previous_value": "hunter1"
            }
        });
        answered("act", receipt, &mut sessions);
        let actions = &sessions["session"].actions;
        let (_, response) = actions.values().next().unwrap();
        let wire = serde_json::to_string(response).unwrap();
        assert!(response.ok, "{wire}");
        assert!(!wire.contains("hunter"), "{wire}");
    }

    #[test]
    fn persistent_worker_fixture_loop() {
        if std::env::var_os("MANVI_TEST_PERSISTENT_WORKER").is_none() {
            return;
        }
        {
            let stdout = io::stdout();
            let mut writer = stdout.lock();
            writer.write_all(b"MANVI_FIXTURE_READY\n").unwrap();
            writer.flush().unwrap();
        }
        let mut reader = BufReader::new(io::stdin());
        let my_pid = std::process::id();
        while let Ok(Some(bytes)) = read_bounded(&mut reader, MAX_WORKER_REQUEST_BYTES) {
            let req: WorkerRequest = serde_json::from_slice(&bytes).unwrap();
            let resp = match req.op.as_str() {
                "attach" => {
                    let attach = req.attach.unwrap();
                    let window = Window {
                        pid: attach.pid,
                        window_id: 7,
                        title: format!("pid:{my_pid}"),
                        process_identity: format!("{}:1:/bank", attach.pid),
                        bounds: desktop_core::Bounds {
                            x: 0.0,
                            y: 0.0,
                            width: 100.0,
                            height: 100.0,
                        },
                        foreground: true,
                        scale: 1.0,
                    };
                    Response::success("worker", serde_json::to_value(window).unwrap())
                }
                "observe" => {
                    let win = req.window.unwrap();
                    if win.title == "CRASH" {
                        std::process::exit(99);
                    }
                    if win.title == "HANG" {
                        let mut sink = Vec::new();
                        let _ = std::io::Read::read_to_end(&mut reader, &mut sink);
                        break;
                    }
                    let node = desktop_core::Node {
                        id: "btn-1".into(),
                        role: "button".into(),
                        name: "Search".into(),
                        value: None,
                        identifier: None,
                        parent: None,
                        bounds: Some(win.bounds),
                        enabled: true,
                        editable: false,
                        actions: vec!["press".into()],
                        handle: desktop_core::NodeHandle::os_path(vec![0]),
                        ..desktop_core::Node::default()
                    };
                    // Answers "unchanged" exactly when the broker offers something
                    // to compare with, as observe_delta does for an idle window.
                    let unchanged = req.previous.is_some();
                    let semantic = req.observe_mode == ObservationMode::Semantic;
                    let obs = Observation {
                        captured_at_ms: if unchanged { 0 } else { now_ms() },
                        tree_at_ms: now_ms(),
                        surface: Surface::from(Window {
                            title: format!("pid:{my_pid}"),
                            ..win
                        }),
                        nodes: if unchanged || semantic {
                            vec![node]
                        } else {
                            let text = desktop_core::Node {
                                id: "ocr-0".into(),
                                source: Some(OCR_TEXT_SOURCE.into()),
                                ..node.clone()
                            };
                            vec![node, text]
                        },
                        screenshot: if unchanged || semantic {
                            None
                        } else {
                            Some(desktop_core::Screenshot {
                                mime_type: "image/png".into(),
                                base64: "AAAA".into(),
                                width: 100,
                                height: 100,
                                delta_rect: None,
                            })
                        },
                        unchanged,
                        mode: req.observe_mode,
                        delta_from_observation_id: req.previous.map(|p| p.observation_id),
                        complete: true,
                        ..Observation::default()
                    };
                    Response::success("worker", serde_json::to_value(obs).unwrap())
                }
                "act" => {
                    let action = req.action.unwrap();
                    let receipt = desktop_core::Receipt {
                        action_id: action.action_id,
                        delivery: Delivery::Sent,
                        dispatched_at_ms: now_ms(),
                        verified: true,
                        pointer_motion: false,
                        input_stamp: None,
                        script_result: None,
                        timings: None,
                        readback: None,
                    };
                    Response::success("worker", serde_json::to_value(receipt).unwrap())
                }
                other => Response::failure("worker", error("unknown", other)),
            };
            output(resp).unwrap();
        }
        std::process::exit(0);
    }

    #[test]
    fn persistent_worker_reuses_one_pid_and_respawns_after_crash_or_timeout() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        struct ResetFixture;
        impl Drop for ResetFixture {
            fn drop(&mut self) {
                *TEST_WORKER_FIXTURE.lock().unwrap() = None;
            }
        }
        *TEST_WORKER_FIXTURE.lock().unwrap() =
            Some("broker::tests::persistent_worker_fixture_loop");
        let _reset = ResetFixture;

        let lease_path = std::env::temp_dir().join(format!(
            "manvi-persistent-worker-test-{}-{}",
            std::process::id(),
            now_ms()
        ));
        let lease_file = std::fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&lease_path)
            .unwrap();
        lease_file.try_lock().unwrap();
        let mut lease = Some(lease_file);
        let mut sessions = HashMap::new();
        let mut pending = HashMap::new();
        let (tx, rx) = mpsc::sync_channel(32);
        let mut counter = 0u64;

        let run_rpc = |req: Request,
                       sessions: &mut HashMap<String, Session>,
                       pending: &mut HashMap<String, Pending>,
                       counter: &mut u64,
                       lease: &mut Option<std::fs::File>| {
            assert!(
                dispatch(&req, sessions, pending, &tx, counter, lease)
                    .unwrap()
                    .is_none()
            );
            let (id, result) = loop {
                let Event::Done(id, result) = rx.recv_timeout(Duration::from_secs(5)).unwrap()
                else {
                    panic!("expected Done event");
                };
                if pending.contains_key(&id) {
                    break (id, result);
                }
            };
            assert_eq!(id, req.id);
            let op = pending.remove(&id).unwrap();
            completed(op, result, sessions, counter, lease, pending).unwrap();
        };

        // 1. Attach spawns a session worker and transfers it into Session.
        run_rpc(
            Request {
                id: "req-attach".into(),
                op: "attach".into(),
                session_id: None,
                run_id: Some("run-1".into()),
                epoch: None,
                payload: json!({
                    "pid": 42,
                    "read_only_targets": [{"role": "button", "name": "Search"}]
                }),
            },
            &mut sessions,
            &mut pending,
            &mut counter,
            &mut lease,
        );
        assert_eq!(sessions.len(), 1);
        let session_id = sessions.keys().next().unwrap().clone();
        let pid_after_attach = sessions[&session_id].worker.as_ref().unwrap().child.id();

        // 2. Observe reuses the exact same worker PID.
        run_rpc(
            Request {
                id: "req-observe".into(),
                op: "observe".into(),
                session_id: Some(session_id.clone()),
                run_id: Some("run-1".into()),
                epoch: Some(1),
                payload: json!({}),
            },
            &mut sessions,
            &mut pending,
            &mut counter,
            &mut lease,
        );
        let pid_after_observe = sessions[&session_id].worker.as_ref().unwrap().child.id();
        assert_eq!(pid_after_attach, pid_after_observe);
        let obs = sessions[&session_id].observation.as_ref().unwrap();
        assert_eq!(obs.surface.title(), format!("pid:{pid_after_attach}"));
        let obs_id = obs.observation_id.clone();

        // 3. Act reuses the exact same worker PID.
        run_rpc(
            Request {
                id: "req-act".into(),
                op: "act".into(),
                session_id: Some(session_id.clone()),
                run_id: Some("run-1".into()),
                epoch: Some(1),
                payload: json!({
                    "action_id": "act-1",
                    "observation_id": obs_id,
                    "target_id": "btn-1",
                    "kind": "press",
                    "effect": "read"
                }),
            },
            &mut sessions,
            &mut pending,
            &mut counter,
            &mut lease,
        );
        let pid_after_act = sessions[&session_id].worker.as_ref().unwrap().child.id();
        assert_eq!(pid_after_attach, pid_after_act);

        // 4. Simulated crash: worker exits mid-observe -> broker clears worker and respawns cleanly on next observe.
        sessions.get_mut(&session_id).unwrap().window.title = "CRASH".into();
        run_rpc(
            Request {
                id: "req-observe-crash".into(),
                op: "observe".into(),
                session_id: Some(session_id.clone()),
                run_id: Some("run-1".into()),
                epoch: Some(1),
                payload: json!({}),
            },
            &mut sessions,
            &mut pending,
            &mut counter,
            &mut lease,
        );
        assert!(sessions[&session_id].worker.is_none());

        sessions.get_mut(&session_id).unwrap().window.title = "OK".into();
        run_rpc(
            Request {
                id: "req-observe-after-crash".into(),
                op: "observe".into(),
                session_id: Some(session_id.clone()),
                run_id: Some("run-1".into()),
                epoch: Some(1),
                payload: json!({}),
            },
            &mut sessions,
            &mut pending,
            &mut counter,
            &mut lease,
        );
        let pid_after_crash = sessions[&session_id].worker.as_ref().unwrap().child.id();
        assert_ne!(pid_after_crash, pid_after_attach);

        // 5. Simulated timeout: worker hangs -> broker kills it, clears worker, and respawns cleanly on next observe.
        sessions.get_mut(&session_id).unwrap().window.title = "HANG".into();
        let hang_req = Request {
            id: "req-observe-hang".into(),
            op: "observe".into(),
            session_id: Some(session_id.clone()),
            run_id: Some("run-1".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        assert!(
            dispatch(
                &hang_req,
                &mut sessions,
                &mut pending,
                &tx,
                &mut counter,
                &mut lease,
            )
            .unwrap()
            .is_none()
        );
        let mut hung = pending.remove("req-observe-hang").unwrap();
        let _ = hung.worker.child.kill();
        completed(
            hung,
            Err(error("helper_timeout", "Native helper deadline exceeded")),
            &mut sessions,
            &mut counter,
            &mut lease,
            &pending,
        )
        .unwrap();
        assert!(sessions[&session_id].worker.is_none());

        sessions.get_mut(&session_id).unwrap().window.title = "OK".into();
        run_rpc(
            Request {
                id: "req-observe-after-timeout".into(),
                op: "observe".into(),
                session_id: Some(session_id.clone()),
                run_id: Some("run-1".into()),
                epoch: Some(1),
                payload: json!({}),
            },
            &mut sessions,
            &mut pending,
            &mut counter,
            &mut lease,
        );
        let pid_after_timeout = sessions[&session_id].worker.as_ref().unwrap().child.id();
        assert_ne!(pid_after_timeout, pid_after_crash);

        // 6. Detach terminates the persistent worker and releases the session.
        let detach_req = Request {
            id: "req-detach".into(),
            op: "detach".into(),
            session_id: Some(session_id.clone()),
            run_id: Some("run-1".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        dispatch(
            &detach_req,
            &mut sessions,
            &mut pending,
            &tx,
            &mut counter,
            &mut lease,
        )
        .unwrap();
        assert!(sessions.is_empty());
        release_idle_lease(&mut lease, &sessions, &pending);
        assert!(lease.is_none());
        let _ = std::fs::remove_file(lease_path);
    }

    /// A broker whose helpers are `persistent_worker_fixture_loop` processes.
    struct Rig {
        sessions: HashMap<String, Session>,
        pending: HashMap<String, Pending>,
        tx: mpsc::SyncSender<Event>,
        rx: mpsc::Receiver<Event>,
        counter: u64,
        lease: Option<std::fs::File>,
        lease_path: std::path::PathBuf,
        calls: usize,
        _serial: std::sync::MutexGuard<'static, ()>,
    }
    impl Drop for Rig {
        fn drop(&mut self) {
            *TEST_WORKER_FIXTURE.lock().unwrap() = None;
            let _ = std::fs::remove_file(&self.lease_path);
        }
    }
    impl Rig {
        fn new(name: &str) -> Self {
            let serial = CHILD_FIXTURE_LOCK.lock().unwrap();
            *TEST_WORKER_FIXTURE.lock().unwrap() =
                Some("broker::tests::persistent_worker_fixture_loop");
            let lease_path = std::env::temp_dir().join(format!(
                "manvi-{name}-{}-{}",
                std::process::id(),
                now_ms()
            ));
            let lease = std::fs::File::create_new(&lease_path).unwrap();
            let (tx, rx) = mpsc::sync_channel(32);
            Self {
                sessions: HashMap::new(),
                pending: HashMap::new(),
                tx,
                rx,
                counter: 0,
                lease: Some(lease),
                lease_path,
                calls: 0,
                _serial: serial,
            }
        }
        fn send(&mut self, op: &str, session: Option<&str>, payload: Value) -> Option<Value> {
            self.calls += 1;
            let request = Request {
                id: format!("call-{}", self.calls),
                op: op.into(),
                session_id: session.map(str::to_owned),
                run_id: Some("run".into()),
                epoch: session.map(|id| self.sessions[id].epoch),
                payload,
            };
            dispatch(
                &request,
                &mut self.sessions,
                &mut self.pending,
                &self.tx,
                &mut self.counter,
                &mut self.lease,
            )
            .unwrap()
        }
        fn finish(&mut self) {
            let Event::Done(id, result) = self.rx.recv_timeout(Duration::from_secs(5)).unwrap()
            else {
                panic!("expected Done")
            };
            let operation = self.pending.remove(&id).unwrap();
            completed(
                operation,
                result,
                &mut self.sessions,
                &mut self.counter,
                &mut self.lease,
                &self.pending,
            )
            .unwrap();
        }
        fn attach(&mut self) -> String {
            let before: HashSet<String> = self.sessions.keys().cloned().collect();
            assert!(self.send("attach", None, json!({"pid": 42})).is_none());
            self.finish();
            let id = self.sessions.keys().find(|id| !before.contains(*id));
            id.expect("attach made a session").clone()
        }
        fn observe(&mut self, session: &str, payload: Value) -> &Observation {
            assert!(self.send("observe", Some(session), payload).is_none());
            self.finish();
            self.sessions[session].observation.as_ref().unwrap()
        }
        fn warm(&self) -> usize {
            self.sessions
                .values()
                .filter(|s| s.worker.is_some())
                .count()
        }
    }

    #[test]
    fn a_semantic_observation_has_no_pixels_and_no_delta() {
        let mut rig = Rig::new("semantic");
        let session = rig.attach();
        rig.observe(&session, Value::Null);
        let seen = rig
            .observe(&session, json!({"mode": "semantic", "delta": true}))
            .clone();
        assert_eq!(seen.mode, ObservationMode::Semantic);
        assert!(!seen.unchanged && seen.screenshot.is_none());
        // It has no pixels to answer a later delta request with.
        assert!(!rig.observe(&session, json!({"delta": true})).unchanged);
    }

    #[test]
    fn a_delta_observation_keeps_the_pixels_and_their_capture_time() {
        let mut rig = Rig::new("delta");
        let session = rig.attach();
        let first = rig.observe(&session, json!({"delta": true})).clone();
        assert!(!first.unchanged, "there was nothing to compare with");

        let same = rig.observe(&session, json!({"delta": true})).clone();
        assert!(same.unchanged);
        assert_eq!(
            same.delta_from_observation_id.as_deref(),
            Some(first.observation_id.as_str())
        );
        assert_ne!(same.observation_id, first.observation_id);
        assert_eq!(same.nodes.len(), 2, "text read from the same pixels stays");
        assert_eq!(
            same.pixels().unwrap().base64,
            first.pixels().unwrap().base64
        );
        assert_eq!(
            same.captured_at_ms, first.captured_at_ms,
            "pixels that were not read again must not look fresh"
        );

        // Delta is opt-in, and `full` wins over it.
        assert!(!rig.observe(&session, Value::Null).unchanged);
        assert!(
            !rig.observe(&session, json!({"delta": true, "full": true}))
                .unchanged
        );
        // Old pixels are taken again before they expire, incomplete ones always.
        let age = OBSERVATION_TTL_MS / 2 + 1_000;
        let held = rig.sessions.get_mut(&session).unwrap();
        held.observation.as_mut().unwrap().captured_at_ms -= age;
        assert!(!rig.observe(&session, json!({"delta": true})).unchanged);
        let held = rig.sessions.get_mut(&session).unwrap();
        held.observation.as_mut().unwrap().complete = false;
        assert!(!rig.observe(&session, json!({"delta": true})).unchanged);
    }

    #[test]
    fn warm_workers_count_against_the_helper_limit() {
        let mut rig = Rig::new("evict");
        let ids: Vec<String> = (0..MAX_HELPERS).map(|_| rig.attach()).collect();
        assert_eq!(rig.warm(), MAX_HELPERS);
        let first = rig.sessions[&ids[0]].worker.as_ref().unwrap().child.id();
        // Using a warm worker evicts nobody.
        rig.observe(&ids[0], Value::Null);
        assert_eq!(rig.warm(), MAX_HELPERS);
        assert_eq!(
            rig.sessions[&ids[0]].worker.as_ref().unwrap().child.id(),
            first
        );
        // One more session ends the longest-idle helper, now the second one.
        rig.attach();
        assert_eq!(rig.warm(), MAX_HELPERS);
        assert!(rig.sessions[&ids[1]].worker.is_none());
        // Its session works on with a new helper.
        assert!(rig.observe(&ids[1], Value::Null).complete);
        assert_eq!(rig.warm(), MAX_HELPERS);
    }

    #[test]
    fn no_worker_stays_warm_while_a_person_has_control() {
        let mut rig = Rig::new("pause");
        let session = rig.attach();
        assert_eq!(rig.warm(), 1);
        let started = Instant::now();
        rig.send("pause", Some(&session), json!({}));
        assert!(started.elapsed() < Duration::from_secs(1));
        assert_eq!(rig.warm(), 0);
        // Observing for the resume does not leave one behind either.
        rig.observe(&session, Value::Null);
        assert_eq!(rig.warm(), 0);
    }

    #[test]
    fn observe_refuses_unknown_payload_fields() {
        let (mut sessions, mut request) = fixture();
        request.op = "observe".into();
        request.payload = json!({"delta": true, "force": true});
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "invalid_request"
        );
    }

    #[test]
    fn recognized_text_accepts_only_an_approved_click() {
        let (mut sessions, mut request) = fixture();
        let session = sessions.get_mut("session").unwrap();
        // Even a trusted read-only selector that matches does not exempt it.
        session.read_only_targets.push(Selector {
            name: Some("Approve Wire".into()),
            ..Selector::default()
        });
        let observed = session.observation.as_mut().unwrap();
        let mut pixels = [200u8, 200, 200, 255].repeat(100 * 100);
        pixels[(15 * 100 + 30) * 4] = 0;
        observed.screenshot = Some(desktop_core::encode_screenshot(100, 100, pixels).unwrap());
        observed.nodes.push(desktop_core::Node {
            id: "ocr-0".into(),
            role: "text".into(),
            name: "Approve Wire".into(),
            bounds: Some(Bounds {
                x: 10.0,
                y: 10.0,
                width: 40.0,
                height: 15.0,
            }),
            enabled: true,
            source: Some(OCR_TEXT_SOURCE.into()),
            ..desktop_core::Node::default()
        });
        request.payload = json!({
            "action_id": "ocr-click",
            "observation_id": "observed",
            "target_id": "ocr-0",
            "kind": "click",
            "effect": "read"
        });
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "approval_required"
        );
        request.payload["kind"] = json!("press");
        assert_eq!(
            dispatch_without_helper(&request, &mut sessions)
                .unwrap_err()
                .code,
            "invalid_action"
        );
    }

    #[test]
    fn attach_refuses_a_protected_region_that_protects_nothing() {
        let request = Request {
            id: "attach".into(),
            op: "attach".into(),
            session_id: None,
            run_id: Some("run".into()),
            epoch: None,
            payload: json!({
                "pid": 42,
                "protected_regions": [{"x": 0.0, "y": 0.0, "width": 0.0, "height": 10.0}]
            }),
        };
        assert_eq!(
            dispatch_without_helper(&request, &mut HashMap::new())
                .unwrap_err()
                .code,
            "invalid_policy"
        );
    }

    #[test]
    fn visual_resolve_target_refuses_semantic_observation() {
        let (mut sessions, _) = visual_fixture();
        let session = sessions.get_mut("session").unwrap();
        let obs = session.observation.as_mut().unwrap();
        obs.mode = ObservationMode::Semantic;
        obs.screenshot = None;
        let anchor = session.visual_targets.values().next().unwrap().1.clone();
        let req = Request {
            id: "resolve-visual".into(),
            op: "resolve_target".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({
                "observation_id": "observed",
                "selector": {"visual": anchor}
            }),
        };
        assert_eq!(
            dispatch_without_helper(&req, &mut sessions)
                .unwrap_err()
                .code,
            "visual_capture_required"
        );
    }

    #[test]
    fn non_drive_modes_reject_focus_and_attach_with_focus() {
        for mode in ["dry_run", "background", "guide"] {
            let attach_req = Request {
                id: format!("attach-{mode}"),
                op: "attach".into(),
                session_id: None,
                run_id: Some("run".into()),
                epoch: None,
                payload: json!({"pid": 42, "focus": true, "mode": mode}),
            };
            let mut sessions = HashMap::new();
            assert_eq!(
                dispatch_without_helper(&attach_req, &mut sessions)
                    .unwrap_err()
                    .code,
                "mode_violation"
            );
        }
        for mode in [
            SessionMode::DryRun,
            SessionMode::Background,
            SessionMode::Guide,
        ] {
            let (mut sessions, _) = fixture();
            sessions.get_mut("session").unwrap().mode = mode;
            let focus_req = Request {
                id: "focus".into(),
                op: "focus".into(),
                session_id: Some("session".into()),
                run_id: Some("run".into()),
                epoch: Some(1),
                payload: Value::Null,
            };
            assert_eq!(
                dispatch_without_helper(&focus_req, &mut sessions)
                    .unwrap_err()
                    .code,
                "mode_violation"
            );
        }
    }

    #[test]
    fn guide_mode_refuses_act_and_non_guide_refuses_overlay() {
        let (mut sessions, act_req) = fixture();
        sessions.get_mut("session").unwrap().mode = SessionMode::Guide;
        assert_eq!(
            dispatch_without_helper(&act_req, &mut sessions)
                .unwrap_err()
                .code,
            "mode_violation"
        );
        let mut human_act = act_req.clone();
        human_act.op = "human_act".into();
        sessions.get_mut("session").unwrap().paused = true;
        assert_eq!(
            dispatch_without_helper(&human_act, &mut sessions)
                .unwrap_err()
                .code,
            "mode_violation"
        );

        // Clearing an overlay with no active overlay process succeeds cleanly in guide mode.
        let clear_req = Request {
            id: "overlay-clear".into(),
            op: "overlay".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({"action_id": "guide:end", "verb": "clear"}),
        };
        let cleared = dispatch_without_helper(&clear_req, &mut sessions)
            .unwrap()
            .unwrap();
        assert_eq!(cleared["action_id"], "guide:end");
        assert_eq!(cleared["rendered"], false);

        // Non-guide modes reject overlay requests.
        for mode in [
            SessionMode::Drive,
            SessionMode::DryRun,
            SessionMode::Background,
        ] {
            let (mut sessions, _) = fixture();
            sessions.get_mut("session").unwrap().mode = mode;
            assert_eq!(
                dispatch_without_helper(&clear_req, &mut sessions)
                    .unwrap_err()
                    .code,
                "mode_violation"
            );
        }
    }

    #[test]
    fn dry_run_mode_refuses_human_act() {
        let (mut sessions, mut req) = fixture();
        let session = sessions.get_mut("session").unwrap();
        session.mode = SessionMode::DryRun;
        session.paused = true;
        req.op = "human_act".into();
        assert_eq!(
            dispatch_without_helper(&req, &mut sessions)
                .unwrap_err()
                .code,
            "mode_violation"
        );
    }

    #[cfg(unix)]
    #[test]
    fn pausing_removes_the_overlay_and_a_stuck_one_does_not_hold_the_broker() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let (mut sessions, _) = fixture();
        let stuck = || {
            let mut command = Command::new("sleep");
            command.arg("30");
            OverlayProcess::spawn(command).unwrap()
        };
        let started = Instant::now();
        let overlay: OverlayCommand =
            serde_json::from_value(json!({"action_id": "guide:end", "verb": "clear"})).unwrap();
        let refused = stuck().send(&overlay, Duration::from_millis(100));
        assert_eq!(refused.unwrap_err().code, "helper_timeout");
        assert!(started.elapsed() < Duration::from_secs(5));

        let session = sessions.get_mut("session").unwrap();
        session.mode = SessionMode::Guide;
        session.overlay = Some(stuck());
        let pause = Request {
            id: "pause".into(),
            op: "pause".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: Value::Null,
        };
        dispatch_without_helper(&pause, &mut sessions).unwrap();
        assert!(sessions["session"].overlay.is_none());
    }

    #[test]
    fn key_chord_approve_and_validation_enforces_normalized_tokens() {
        let (mut sessions, _) = fixture();
        let mut pending = HashMap::new();
        let (tx, _rx) = mpsc::sync_channel(8);
        let mut counter = 0;

        // Valid key_chord approve succeeds and returns a single-use approval_id.
        let approve_ok = Request {
            id: "approve-chord-1".into(),
            op: "approve".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({
                "action_id": "chord-1",
                "observation_id": "observed",
                "target_id": "field",
                "kind": "key_chord",
                "modifiers": ["ctrl", "shift"],
                "key": "tab",
                "effect": "read"
            }),
        };
        let approved = dispatch(
            &approve_ok,
            &mut sessions,
            &mut pending,
            &tx,
            &mut counter,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert!(approved["approval_id"].as_str().is_some());

        // Invalid modifier alias ("cmd" instead of normalized "meta") is rejected.
        let approve_bad_mod = Request {
            id: "approve-chord-2".into(),
            op: "approve".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({
                "action_id": "chord-2",
                "observation_id": "observed",
                "target_id": "field",
                "kind": "key_chord",
                "modifiers": ["cmd"],
                "key": "f",
                "effect": "read"
            }),
        };
        assert_eq!(
            dispatch(
                &approve_bad_mod,
                &mut sessions,
                &mut pending,
                &tx,
                &mut counter,
                &mut None,
            )
            .unwrap_err()
            .code,
            "invalid_action"
        );

        // Missing key is rejected.
        let approve_no_key = Request {
            id: "approve-chord-3".into(),
            op: "approve".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({
                "action_id": "chord-3",
                "observation_id": "observed",
                "target_id": "field",
                "kind": "key_chord",
                "modifiers": ["ctrl"],
                "effect": "read"
            }),
        };
        assert_eq!(
            dispatch(
                &approve_no_key,
                &mut sessions,
                &mut pending,
                &tx,
                &mut counter,
                &mut None,
            )
            .unwrap_err()
            .code,
            "invalid_action"
        );
    }

    #[test]
    fn script_action_fails_closed_without_sandbox_manifest() {
        let (mut sessions, mut request) = fixture();
        request.payload = json!({
            "action_id": "script-1",
            "observation_id": "observed",
            "target_id": "sandbox",
            "kind": "run_command",
            "argv": ["/bin/echo", "hi"],
            "effect": "read"
        });
        let err = dispatch_without_helper(&request, &mut sessions).unwrap_err();
        assert_eq!(err.code, "sandbox_required");
        assert_eq!(err.delivery, Delivery::NotSent);
    }

    #[test]
    fn change_effect_script_requires_single_use_approval_bound_to_epoch() {
        let (mut sessions, mut request) = fixture();
        sessions.get_mut("session").unwrap().sandbox = Some(SandboxManifest {
            read_paths: vec!["/tmp".into()],
            write_paths: vec!["/tmp".into()],
            allowed_binaries: vec![DEFAULT_SHELL.into()],
            network_mode: desktop_core::NetworkEgressMode::DenyAll,
            network_egress: vec![],
            denied_paths: vec![],
            max_timeout_ms: Some(2_000),
            max_output_bytes: Some(desktop_core::MAX_TEXT_BYTES),
        });
        request.payload = json!({
            "action_id": "script-change-1",
            "observation_id": "observed",
            "target_id": "sandbox",
            "kind": "run_script",
            "script": "echo ok",
            "effect": "change"
        });
        // Acting without approval_id fails closed before spawning any worker.
        let err = dispatch_without_helper(&request, &mut sessions).unwrap_err();
        assert_eq!(err.code, "approval_required");
        assert_eq!(err.delivery, Delivery::NotSent);

        // Requesting approval binds the exact script action and epoch.
        let mut approve_req = request.clone();
        approve_req.id = "approve-1".into();
        approve_req.op = "approve".into();
        let approved = dispatch_without_helper(&approve_req, &mut sessions)
            .unwrap()
            .unwrap();
        let approval_id = approved["approval_id"].as_str().unwrap().to_string();
        assert!(sessions["session"].approvals.contains_key(&approval_id));

        // Mutating the script after approval invalidates the approval binding.
        let mut tampered = request.clone();
        tampered.id = "tampered-1".into();
        tampered.payload = json!({
            "action_id": "script-change-1",
            "observation_id": "observed",
            "target_id": "sandbox",
            "kind": "run_script",
            "script": "echo tampered",
            "effect": "change",
            "approval_id": approval_id
        });
        let err = dispatch_without_helper(&tampered, &mut sessions).unwrap_err();
        assert_eq!(err.code, "approval_required");
    }

    #[test]
    fn attach_rejects_sandbox_manifest_allowing_local_or_devcouncil() {
        let mut sessions = HashMap::new();
        let req = Request {
            id: "attach-bad-sb".into(),
            op: "attach".into(),
            session_id: None,
            run_id: Some("run-1".into()),
            epoch: None,
            payload: json!({
                "pid": 42,
                "sandbox": {
                    "read_paths": ["/repo/.devcouncil"],
                    "allowed_binaries": ["/bin/cat"]
                }
            }),
        };
        let err = dispatch_without_helper(&req, &mut sessions).unwrap_err();
        assert_eq!(err.code, "invalid_sandbox");
    }

    #[test]
    fn a_script_runs_for_as_long_as_its_manifest_allows() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        *TEST_WORKER_FIXTURE.lock().unwrap() = Some("broker::tests::no_such_fixture");
        let mut worker = WorkerRequest {
            op: "act".into(),
            ..WorkerRequest::default()
        };
        worker.action = Some(
            serde_json::from_value(json!({
                "action_id": "s", "observation_id": "o", "target_id": "t",
                "kind": "run_script", "script": "true", "effect": "read", "timeout_ms": 60_000,
            }))
            .unwrap(),
        );
        worker.sandbox = Some(SandboxManifest {
            max_timeout_ms: Some(30_000),
            ..SandboxManifest::default()
        });
        let (tx, _rx) = mpsc::sync_channel(4);
        let path = std::env::temp_dir().join(format!("manvi-script-time-{}", std::process::id()));
        let lease = std::fs::File::create(&path).unwrap();
        let (_, request) = fixture();
        let pending = start(request, worker, tx, None, Some(&lease), None);
        *TEST_WORKER_FIXTURE.lock().unwrap() = None;
        std::fs::remove_file(path).unwrap();
        assert_eq!(
            pending.unwrap().deadline,
            HELPER_TIMEOUT + Duration::from_secs(30)
        );
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn the_worker_runs_scripts_by_mode_and_never_without_a_manifest() {
        let request = |mode, sandbox| {
            let mut worker = WorkerRequest {
                op: "act".into(),
                ..WorkerRequest::default()
            };
            worker.mode = mode;
            worker.sandbox = sandbox;
            worker.action = Some(
                serde_json::from_value(json!({
                    "action_id": "s", "observation_id": "o", "target_id": "t",
                    "kind": "run_script", "script": "echo ran", "effect": "read",
                }))
                .unwrap(),
            );
            platform(worker)
        };
        let manifest = Some(SandboxManifest {
            allowed_binaries: vec!["sh".into()],
            ..SandboxManifest::default()
        });
        assert_eq!(
            request(SessionMode::Drive, None).unwrap_err().code,
            "sandbox_required"
        );
        let ran = request(SessionMode::Background, manifest.clone()).unwrap();
        assert_eq!(ran["script_result"]["stdout_preview"], "ran\n");
        let rehearsed = request(SessionMode::DryRun, manifest.clone()).unwrap();
        assert_eq!(rehearsed["delivery"], "dry_run");
        assert!(rehearsed.get("script_result").is_none());
        assert_eq!(
            request(SessionMode::Guide, manifest).unwrap_err().code,
            "mode_violation"
        );
    }

    #[cfg(unix)]
    #[test]
    fn a_guide_session_only_observes_and_shows_overlays() {
        let _fixture_guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        let (mut sessions, mut act) = fixture();
        sessions.get_mut("session").unwrap().mode = SessionMode::Guide;
        for op in ["act", "human_act", "approve", "focus"] {
            act.op = op.into();
            let refused = dispatch_without_helper(&act, &mut sessions).unwrap_err();
            assert_eq!(refused.code, "mode_violation", "{op}");
        }

        // The helper's answer comes back as the receipt, and the helper stays
        // for the next command.
        let answer = Response::success("overlay", json!({"action_id": "guide:1"}));
        let mut command = Command::new("sh");
        command
            .args(["-c", "while read -r _; do printf '%s\\n' \"$0\"; done"])
            .arg(serde_json::to_string(&answer).unwrap());
        sessions.get_mut("session").unwrap().overlay =
            Some(OverlayProcess::spawn(command).unwrap());
        let overlay = |payload: Value| Request {
            id: "overlay".into(),
            op: "overlay".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload,
        };
        let mut highlight = json!({
            "action_id": "guide:1",
            "observation_id": "observed",
            "verb": "highlight",
            "bounds": {"x": 10.0, "y": 10.0, "width": 50.0, "height": 20.0},
            "label": "Member ID"
        });
        assert!(!owns_input(&overlay(highlight.clone())));
        for _ in 0..2 {
            let shown = dispatch_without_helper(&overlay(highlight.clone()), &mut sessions)
                .unwrap()
                .unwrap();
            assert_eq!(shown["action_id"], "guide:1");
        }
        assert!(sessions["session"].overlay.is_some());

        // A command the helper refuses takes the mark before it down as well.
        let refusal = Response::failure("overlay", error("native_api", "no"));
        let mut command = Command::new("sh");
        command
            .args(["-c", "while read -r _; do printf '%s\\n' \"$0\"; done"])
            .arg(serde_json::to_string(&refusal).unwrap());
        sessions.get_mut("session").unwrap().overlay =
            Some(OverlayProcess::spawn(command).unwrap());
        let failed =
            dispatch_without_helper(&overlay(highlight.clone()), &mut sessions).unwrap_err();
        assert_eq!(failed.code, "native_api");
        assert!(sessions["session"].overlay.is_none());

        // Geometry of an observation that is no longer current is refused.
        highlight["observation_id"] = json!("older");
        let stale = dispatch_without_helper(&overlay(highlight), &mut sessions).unwrap_err();
        assert_eq!(stale.code, "stale_observation");

        let clear = overlay(json!({"action_id": "guide:2", "verb": "clear"}));
        let cleared = dispatch_without_helper(&clear, &mut sessions)
            .unwrap()
            .unwrap();
        assert_eq!(cleared["verb"], "clear");
        assert!(sessions["session"].overlay.is_none());
    }

    #[test]
    fn dom_actions_are_refused_before_a_helper_starts() {
        for kind in ["dom_query", "dom_write", "dom_readback", "dom_frame_state"] {
            let (mut sessions, mut act) = fixture();
            act.payload["kind"] = json!(kind);
            let refused = dispatch_without_helper(&act, &mut sessions).unwrap_err();
            assert_eq!(refused.code, "unsupported_action", "{kind}");
            assert_eq!(refused.delivery, Delivery::NotSent);
        }
    }

    #[test]
    fn ax_debounce_quiet_sheet_and_max_windows() {
        let t0 = Instant::now();
        let mut d = AxDebounceState::default();
        assert!(d.deadline().is_none());

        // Regular notification: 50ms quiet window.
        d.record(AXEventKind::ValueChanged, t0);
        assert_eq!(d.deadline(), Some(t0 + Duration::from_millis(50)));
        assert!(!d.take_ready(t0 + Duration::from_millis(49)));
        // Another notification at +30ms slides the quiet window to +80ms.
        d.record(
            AXEventKind::FocusedElementChanged,
            t0 + Duration::from_millis(30),
        );
        assert_eq!(d.deadline(), Some(t0 + Duration::from_millis(80)));
        assert!(!d.take_ready(t0 + Duration::from_millis(79)));
        assert!(d.take_ready(t0 + Duration::from_millis(80)));
        assert!(d.deadline().is_none());

        // Sheet/window creation notification: 250ms grace window.
        d.record(AXEventKind::SheetCreated, t0);
        assert_eq!(d.deadline(), Some(t0 + Duration::from_millis(250)));
        assert!(!d.take_ready(t0 + Duration::from_millis(249)));
        assert!(d.take_ready(t0 + Duration::from_millis(250)));

        // Window creation followed by value change at +150ms caps at 350ms max wait.
        d.record(AXEventKind::WindowCreated, t0);
        d.record(AXEventKind::ValueChanged, t0 + Duration::from_millis(150));
        assert_eq!(d.deadline(), Some(t0 + Duration::from_millis(350)));
        assert!(!d.take_ready(t0 + Duration::from_millis(349)));
        assert!(d.take_ready(t0 + Duration::from_millis(350)));

        // Sustained rapid burst every 20ms still caps at 350ms from first event.
        for step in 0..20 {
            d.record(
                AXEventKind::ValueChanged,
                t0 + Duration::from_millis(step * 20),
            );
        }
        assert_eq!(d.deadline(), Some(t0 + Duration::from_millis(350)));
        assert!(d.take_ready(t0 + Duration::from_millis(350)));
    }

    #[test]
    fn bounded_push_queue_drops_oldest_snapshots() {
        let mut q = BoundedPushQueue::new(2);
        for i in 1..=5_u64 {
            let obs = Observation {
                observation_id: format!("obs-{i}"),
                ..Observation::default()
            };
            q.push_drop_oldest(ObservationEvent::ax_observation("s1", 1, obs));
        }
        assert_eq!(q.dropped, 3);
        assert_eq!(q.pop().unwrap().observation.observation_id, "obs-4");
        assert_eq!(q.pop().unwrap().observation.observation_id, "obs-5");
        assert!(q.pop().is_none());
    }

    #[test]
    fn prepare_pushed_observation_strips_screenshot_stamp_and_secure_values() {
        let obs = Observation {
            screenshot: Some(desktop_core::Screenshot {
                mime_type: "image/png".into(),
                base64: "AAAA".into(),
                width: 10,
                height: 10,
                delta_rect: None,
            }),
            input_stamp: Some(InputStamp::windows_last_input(42)),
            nodes: vec![desktop_core::Node {
                id: "pw".into(),
                role: "text_field".into(),
                name: "Password".into(),
                value: Some("secret-123".into()),
                secure: true,
                ..desktop_core::Node::default()
            }],
            ..Observation::default()
        };
        let mut counter = 0;
        let ev = prepare_pushed_observation(obs, "sess-1", 3, &mut counter);
        assert_eq!(ev.event, desktop_core::EVENT_AX_OBSERVATION);
        assert_eq!(ev.session_id, "sess-1");
        assert_eq!(ev.epoch, 3);
        assert_eq!(ev.observation.epoch, 3);
        assert_eq!(ev.observation.mode, ObservationMode::Semantic);
        assert!(ev.observation.screenshot.is_none());
        assert!(ev.observation.input_stamp.is_none());
        assert!(ev.observation.nodes[0].value.is_none());
        assert!(!ev.observation.observation_id.is_empty());
    }

    #[cfg(not(target_os = "macos"))]
    #[test]
    fn subscribe_ax_returns_unsupported_platform_on_non_macos() {
        let _guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        *TEST_AX_WATCHER_FIXTURE.lock().unwrap() = None;
        let (mut sessions, _) = fixture();
        let req = Request {
            id: "sub-1".into(),
            op: "subscribe_ax".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        let err = dispatch_without_helper(&req, &mut sessions).unwrap_err();
        assert_eq!(err.code, "unsupported_platform");
        assert_eq!(err.delivery, Delivery::NotSent);
        assert!(sessions["session"].ax_watcher.is_none());
    }

    #[cfg(unix)]
    #[test]
    fn ax_watcher_tears_down_on_unsubscribe_pause_and_detach() {
        let spawn_fake_watcher = |tx: mpsc::SyncSender<Event>| {
            let mut cmd = Command::new("sh");
            cmd.args([
                "-c",
                r#"printf '{"id":"ax-watcher","ok":true,"result":{"ready":true}}\n'; printf '{"kind":"value_changed","seq":1,"timestamp_ms":1}\n'; while read -r _; do :; done"#,
            ]);
            AxWatcherProcess::spawn(cmd, "session".into(), 1, 1, tx, None).unwrap()
        };

        // 1. Unsubscribe drops watcher and clears debounce state.
        let (mut sessions, _) = fixture();
        let (tx, rx) = mpsc::sync_channel(8);
        sessions.get_mut("session").unwrap().ax_watcher = Some(spawn_fake_watcher(tx));
        sessions
            .get_mut("session")
            .unwrap()
            .ax_debounce
            .record(AXEventKind::ValueChanged, Instant::now());
        // Verify notification arrived from watcher subprocess.
        let ev = rx.recv_timeout(Duration::from_secs(2)).unwrap();
        assert!(matches!(ev, Event::AxReady));
        let events = sessions["session"]
            .ax_watcher
            .as_ref()
            .unwrap()
            .drain_events();
        assert_eq!(events.len(), 1);
        assert_eq!(events[0].session_id, "session");
        assert_eq!(events[0].kind, AXEventKind::ValueChanged);
        let unsub = Request {
            id: "unsub-1".into(),
            op: "unsubscribe_ax".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        let reply = dispatch_without_helper(&unsub, &mut sessions)
            .unwrap()
            .unwrap();
        assert_eq!(reply["subscribed"], false);
        assert!(sessions["session"].ax_watcher.is_none());
        assert!(sessions["session"].ax_debounce.deadline().is_none());

        // 2. Pause tears down watcher.
        let (tx2, _rx2) = mpsc::sync_channel(8);
        sessions.get_mut("session").unwrap().ax_watcher = Some(spawn_fake_watcher(tx2));
        let pause = Request {
            id: "pause-1".into(),
            op: "pause".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        dispatch_without_helper(&pause, &mut sessions).unwrap();
        assert!(sessions["session"].ax_watcher.is_none());

        // 3. Detach tears down watcher and removes session.
        let (mut sessions, _) = fixture();
        let (tx3, _rx3) = mpsc::sync_channel(8);
        sessions.get_mut("session").unwrap().ax_watcher = Some(spawn_fake_watcher(tx3));
        let detach = Request {
            id: "detach-1".into(),
            op: "detach".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: json!({}),
        };
        dispatch_without_helper(&detach, &mut sessions).unwrap();
        assert!(!sessions.contains_key("session"));
    }

    #[test]
    fn ax_watcher_fixture_process() {
        if std::env::var_os("MANVI_TEST_AX_WATCHER").is_none() {
            return;
        }
        println!("MANVI_AX_FIXTURE_READY");
        let ready = Response::success("ax-watcher", json!({"ready": true}));
        println!("{}", serde_json::to_string(&ready).unwrap());
        let events = [
            AXWatcherFrame {
                kind: desktop_core::AXEventKind::FocusedElementChanged,
                seq: 1,
                timestamp_ms: 1001,
            },
            AXWatcherFrame {
                kind: desktop_core::AXEventKind::SheetCreated,
                seq: 2,
                timestamp_ms: 1002,
            },
        ];
        for frame in events {
            println!("{}", serde_json::to_string(&frame).unwrap());
        }
        // Stay alive until broker closes stdin on unsubscribe/detach/exit.
        let mut line = String::new();
        let _ = io::stdin().read_line(&mut line);
    }

    #[test]
    fn subscribe_ax_streams_events_and_tears_down_on_unsubscribe_and_detach() {
        let _guard = CHILD_FIXTURE_LOCK.lock().unwrap();
        struct ResetFixture;
        impl Drop for ResetFixture {
            fn drop(&mut self) {
                *TEST_AX_WATCHER_FIXTURE.lock().unwrap() = None;
            }
        }
        *TEST_AX_WATCHER_FIXTURE.lock().unwrap() =
            Some("broker::tests::ax_watcher_fixture_process");
        let _reset = ResetFixture;

        let (mut sessions, _) = fixture();
        let mut pending = HashMap::new();
        let (tx, rx) = mpsc::sync_channel(16);

        let sub_req = Request {
            id: "sub-1".into(),
            op: "subscribe_ax".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: Value::Null,
        };
        let reply = dispatch(
            &sub_req,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(reply["subscribed"], json!(true));
        assert_eq!(reply["pid"], json!(1));
        let first_pid = sessions["session"].ax_watcher.as_ref().unwrap().child.id();

        // Idempotent subscribe reuses the existing watcher child.
        let sub_req2 = Request {
            id: "sub-2".into(),
            ..sub_req.clone()
        };
        let reply2 = dispatch(
            &sub_req2,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(reply2["subscribed"], json!(true));
        assert_eq!(
            sessions["session"].ax_watcher.as_ref().unwrap().child.id(),
            first_pid
        );

        // Wait for the watcher's pushed frames to arrive via Event::AxReady.
        let mut collected = Vec::new();
        let deadline = Instant::now() + Duration::from_secs(2);
        while collected.len() < 2 && Instant::now() < deadline {
            let _ = rx.recv_timeout(Duration::from_millis(20));
            if let Some(watcher) = &sessions["session"].ax_watcher {
                collected.extend(watcher.drain_events());
            }
        }
        assert_eq!(collected.len(), 2);
        assert_eq!(collected[0].session_id, "session");
        assert_eq!(collected[0].epoch, 1);
        assert_eq!(collected[0].pid, 1);
        assert_eq!(
            collected[0].kind,
            desktop_core::AXEventKind::FocusedElementChanged
        );
        assert_eq!(collected[0].seq, 1);
        assert_eq!(collected[1].kind, desktop_core::AXEventKind::SheetCreated);
        assert_eq!(collected[1].seq, 2);

        // Verify BrokerEvent envelope encoding.
        let env = BrokerEvent::ax_event(collected[0].clone()).unwrap();
        assert_eq!(env.event, "ax_event");
        assert_eq!(env.payload["kind"], json!("focused_element_changed"));

        // Explicit unsubscribe tears down watcher.
        let unsub_req = Request {
            id: "unsub-1".into(),
            op: "unsubscribe_ax".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: Value::Null,
        };
        let unsub_reply = dispatch(
            &unsub_req,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert_eq!(unsub_reply["subscribed"], json!(false));
        assert!(sessions["session"].ax_watcher.is_none());

        // Re-subscribe, then detach must tear down watcher automatically.
        let sub_req3 = Request {
            id: "sub-3".into(),
            ..sub_req
        };
        let _ = dispatch(
            &sub_req3,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert!(sessions["session"].ax_watcher.is_some());

        let detach_req = Request {
            id: "detach-1".into(),
            op: "detach".into(),
            session_id: Some("session".into()),
            run_id: Some("run".into()),
            epoch: Some(1),
            payload: Value::Null,
        };
        let _ = dispatch(
            &detach_req,
            &mut sessions,
            &mut pending,
            &tx,
            &mut 0,
            &mut None,
        )
        .unwrap()
        .unwrap();
        assert!(!sessions.contains_key("session"));
    }

    #[cfg(unix)]
    #[test]
    fn one_notification_is_forwarded_and_arms_the_debounced_capture() {
        let (mut sessions, _) = fixture();
        let (tx, rx) = mpsc::sync_channel(8);
        let mut cmd = Command::new("sh");
        cmd.args([
            "-c",
            r#"printf '{"id":"ax-watcher","ok":true,"result":{"ready":true}}\n'; printf '{"kind":"sheet_created","seq":1,"timestamp_ms":1}\n'; while read -r _; do :; done"#,
        ]);
        let session = sessions.get_mut("session").unwrap();
        session.ax_watcher =
            Some(AxWatcherProcess::spawn(cmd, "session".into(), 1, 1, tx, None).unwrap());
        assert!(matches!(
            rx.recv_timeout(Duration::from_secs(2)).unwrap(),
            Event::AxReady
        ));
        drain_ax_events(&mut sessions).unwrap();
        let session = &sessions["session"];
        assert!(session.ax_debounce.deadline().is_some());
        assert!(session.ax_debounce.sheet_or_window);
        assert!(
            session
                .ax_watcher
                .as_ref()
                .unwrap()
                .drain_events()
                .is_empty()
        );
    }
}

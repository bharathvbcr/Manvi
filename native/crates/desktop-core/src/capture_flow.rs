//! Platform-neutral ordering of one observation and of the attach settle wait.
//!
//! The order in which a backend enumerates windows, walks the accessibility
//! tree and takes the image is what the privacy masking depends on: the image
//! must be bracketed by trees that are equal, so a node's bounds describe the
//! pixels that were captured. That order used to live inline in the macOS
//! backend, where it can only be exercised against a live screen. It lives here
//! so it is exercised with a scripted source instead; a backend only supplies
//! the three primitive reads.
use crate::{
    Bounds, Node, Observation, ObservationMode, ObservationTimings, Result, Screenshot, Window,
    WorkerRequest, elapsed_ms, encode_screenshot, err, is_password_node, mask_password_fields,
    ocr::{OcrEngine, run_ocr_fallback, should_run_ocr},
    state_difference, state_fingerprint,
    visual::decode_frame,
};
use serde::{Deserialize, Serialize};
use std::time::Instant;

/// Pause between the first tree walk and the image. Long enough that an
/// asynchronous repaint triggered by the walk has landed before the pixels are
/// taken, short enough not to dominate an observation.
pub const OBSERVE_SETTLE_MS: u64 = 150;

/// One accessibility walk: the nodes, whether the walk reached every node
/// within the node and depth limits, and whether the window was the foreground
/// window when it ended.
#[derive(Debug, Clone)]
pub struct TreeRead {
    pub nodes: Vec<Node>,
    pub complete: bool,
    pub foreground: bool,
}

/// The three primitive reads a backend supplies, plus a clock. Nothing here
/// retains a read: the flow keeps only what it returns.
pub trait CaptureSource {
    /// One window enumeration; metadata only, no image.
    fn window(&mut self) -> Result<Window>;
    /// One accessibility walk of `window`.
    fn tree(&mut self, window: &Window) -> Result<TreeRead>;
    /// One window enumeration plus one image of the window it selected.
    fn image(&mut self, window: &Window) -> Result<(Window, Screenshot)>;
    fn now_ms(&self) -> u64;
    fn pause_ms(&mut self, ms: u64);
}

/// An observation whose tree and image passed the bracketing checks.
#[derive(Debug)]
pub struct BracketedObservation {
    pub window: Window,
    pub nodes: Vec<Node>,
    pub complete: bool,
    pub tree_at_ms: u64,
    pub captured_at_ms: u64,
    pub screenshot: Screenshot,
    pub timings: ObservationTimings,
}

/// A semantic-only observation: one window identity check and one accessibility
/// tree walk, with no settle pause, no screenshot capture, and no second walk.
#[derive(Debug)]
pub struct SemanticObservation {
    pub window: Window,
    pub timings: ObservationTimings,
    pub nodes: Vec<Node>,
    pub complete: bool,
    pub tree_at_ms: u64,
    pub captured_at_ms: u64,
}

fn same_tree(a: &TreeRead, b: &TreeRead) -> Result<bool> {
    Ok(a.complete == b.complete && state_fingerprint(&a.nodes)? == state_fingerprint(&b.nodes)?)
}

/// What the previous complete, bracketed observation of a session looked like.
/// Supplying it lets [`observe_delta`] answer "nothing changed" after one walk.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PreviousObservation {
    pub observation_id: String,
    /// [`state_fingerprint`] of the previous accessibility nodes.
    pub state: String,
    pub window: Window,
}

/// Outcome of a change-gated observation.
#[derive(Debug)]
pub enum DeltaObservation {
    /// The tree and the window equal the previous observation: no pause, no
    /// image and no second walk ran. Pixels were NOT read again.
    Unchanged {
        window: Window,
        nodes: Vec<Node>,
        tree_at_ms: u64,
        timings: ObservationTimings,
    },
    /// First observation, or something changed: the bracketed capture ran.
    Changed(BracketedObservation),
}

/// Observe once: window metadata, tree, pause, image, tree.
///
/// Two window enumerations (one for the metadata the walk needs, one inside the
/// image capture), two walks and one image. The image that is returned is
/// bracketed by two equal walks at least [`OBSERVE_SETTLE_MS`] apart, so the
/// bounds of every node describe the pixels that were taken. No image is taken
/// that is not returned.
pub fn observe_bracketed<S: CaptureSource>(
    src: &mut S,
    expected_identity: &str,
) -> Result<BracketedObservation> {
    let walk = first_walk(src, expected_identity)?;
    bracket(src, walk)
}

/// Observe with an early answer. After the first walk, a complete tree whose
/// fingerprint, window identity, title, bounds and scale all equal `previous`
/// is reported as [`DeltaObservation::Unchanged`]. Everything else runs the
/// rest of [`observe_bracketed`], starting from the walk already taken.
///
/// Accessibility says nothing about pixels it does not describe (a canvas, a
/// video), so a caller must ask for this explicitly and keep the capture time
/// of the image it already holds.
pub fn observe_delta<S: CaptureSource>(
    src: &mut S,
    expected_identity: &str,
    previous: Option<&PreviousObservation>,
) -> Result<DeltaObservation> {
    let walk = first_walk(src, expected_identity)?;
    let (window, first) = (&walk.window, &walk.read);
    if let Some(previous) = previous
        && first.complete
        && previous.window.process_identity == window.process_identity
        && previous.window.window_id == window.window_id
        && previous.window.title == window.title
        && previous.window.bounds.near(window.bounds, 0.0)
        && previous.window.scale == window.scale
        && previous.state == state_fingerprint(&first.nodes)?
    {
        return Ok(DeltaObservation::Unchanged {
            window: walk.window,
            nodes: walk.read.nodes,
            tree_at_ms: walk.tree_at_ms,
            timings: walk.timings,
        });
    }
    bracket(src, walk).map(DeltaObservation::Changed)
}

/// What is known after the first walk, whichever way the observation goes on.
struct FirstWalk {
    window: Window,
    read: TreeRead,
    tree_at_ms: u64,
    timings: ObservationTimings,
}

fn first_walk<S: CaptureSource>(src: &mut S, expected_identity: &str) -> Result<FirstWalk> {
    let mut window = src.window()?;
    if window.process_identity != expected_identity {
        return Err(err(
            "process_changed",
            "Application process identity changed",
        ));
    }
    let tree_at_ms = src.now_ms();
    let walk1_started = Instant::now();
    let first = src.tree(&window)?;
    let tree_walk_1_ms = elapsed_ms(walk1_started);
    window.foreground = first.foreground;
    Ok(FirstWalk {
        window,
        read: first,
        tree_at_ms,
        timings: ObservationTimings {
            tree_walk_1_ms: Some(tree_walk_1_ms),
            ..ObservationTimings::default()
        },
    })
}

fn bracket<S: CaptureSource>(src: &mut S, walk: FirstWalk) -> Result<BracketedObservation> {
    let FirstWalk {
        mut window,
        read: first,
        tree_at_ms,
        timings,
    } = walk;
    let settle_started = Instant::now();
    src.pause_ms(OBSERVE_SETTLE_MS);
    let settle_pause_ms = elapsed_ms(settle_started);
    let capture_started = Instant::now();
    let (captured, screenshot) = src.image(&window)?;
    let screenshot_capture_ms = elapsed_ms(capture_started);
    if captured.process_identity != window.process_identity
        || !captured.bounds.near(window.bounds, 0.0)
        || captured.scale != window.scale
    {
        return Err(err(
            "observation_inconsistent",
            "Window geometry changed between accessibility and image capture",
        ));
    }
    let walk2_started = Instant::now();
    let stable = src.tree(&window)?;
    let tree_walk_2_ms = elapsed_ms(walk2_started);
    if !same_tree(&first, &stable)? {
        return Err(err(
            "observation_inconsistent",
            format!(
                "Accessibility state changed between two scoped captures: {}",
                state_difference(&first.nodes, &stable.nodes)
            ),
        ));
    }
    window.foreground = stable.foreground;
    Ok(BracketedObservation {
        window,
        nodes: first.nodes,
        complete: first.complete,
        tree_at_ms,
        captured_at_ms: src.now_ms(),
        screenshot,
        timings: ObservationTimings {
            settle_pause_ms: Some(settle_pause_ms),
            screenshot_capture_ms: Some(screenshot_capture_ms),
            tree_walk_2_ms: Some(tree_walk_2_ms),
            ..timings
        },
    })
}

/// Runs the observation a worker request asks for and shapes it as the wire
/// [`Observation`]. Every backend goes through here, so a mode exists once. The
/// caller adds what only it knows: the input stamp and pointer motion.
///
/// After the capture, password fields are blacked out of the image, and `ocr`
/// reads a window whose tree says little.
pub fn observe_requested<S: CaptureSource>(
    src: &mut S,
    ocr: &dyn OcrEngine,
    request: &WorkerRequest,
) -> Result<Observation> {
    let expected = request
        .window
        .as_ref()
        .ok_or_else(|| err("invalid_request", "Window required"))?;
    if request.observe_mode == ObservationMode::Semantic {
        let seen = observe_semantic(src, &expected.process_identity)?;
        // A tree that says little is read from the pixels as well, so such a
        // window is captured in full; `Observation::mode` says which it was.
        if !should_run_ocr(&seen.nodes, seen.complete) {
            return Ok(Observation {
                mode: ObservationMode::Semantic,
                captured_at_ms: seen.captured_at_ms,
                tree_at_ms: seen.tree_at_ms,
                surface: seen.window.into(),
                nodes: seen.nodes,
                complete: seen.complete,
                timings: Some(seen.timings),
                ..Observation::default()
            });
        }
    }
    let previous = request.previous.as_ref();
    let mut observation = Observation::default();
    let complete = match observe_delta(src, &expected.process_identity, previous)? {
        DeltaObservation::Unchanged {
            window,
            nodes,
            tree_at_ms,
            timings,
        } => {
            observation.timings = Some(timings);
            observation.unchanged = true;
            observation.delta_from_observation_id = previous.map(|p| p.observation_id.clone());
            observation.tree_at_ms = tree_at_ms;
            observation.surface = window.into();
            observation.nodes = nodes;
            true
        }
        DeltaObservation::Changed(bracketed) => {
            observation.captured_at_ms = bracketed.captured_at_ms;
            observation.tree_at_ms = bracketed.tree_at_ms;
            observation.surface = bracketed.window.into();
            observation.timings = Some(bracketed.timings);
            observation.nodes = bracketed.nodes;
            observation.screenshot = Some(bracketed.screenshot);
            finish_image(
                &mut observation,
                bracketed.complete,
                ocr,
                &request.protected_regions,
            )?;
            bracketed.complete
        }
    };
    observation.complete = complete;
    if !complete {
        observation.truncated_reason = Some("node_or_depth_limit".into());
    }
    Ok(observation)
}

/// Observe once in semantic-only mode: window metadata and one accessibility
/// tree walk. No settle pause, no screenshot capture, and no second walk.
pub fn observe_semantic<S: CaptureSource>(
    src: &mut S,
    expected_identity: &str,
) -> Result<SemanticObservation> {
    let walk = first_walk(src, expected_identity)?;
    Ok(SemanticObservation {
        window: walk.window,
        nodes: walk.read.nodes,
        complete: walk.read.complete,
        tree_at_ms: walk.tree_at_ms,
        timings: walk.timings,
        captured_at_ms: src.now_ms(),
    })
}

/// Works on the captured pixels before anything leaves the helper. The bracket
/// just proved that the nodes describe the image, so their bounds can be used.
fn finish_image(
    observation: &mut Observation,
    complete: bool,
    ocr: &dyn OcrEngine,
    protected_regions: &[Bounds],
) -> Result<()> {
    let recognize = should_run_ocr(&observation.nodes, complete);
    if !recognize && !observation.nodes.iter().any(is_password_node) {
        return Ok(());
    }
    let window = observation.os_window()?;
    let mut image = decode_frame(
        observation
            .pixels()
            .ok_or_else(|| err("screenshot_required", "The capture returned no image"))?,
    )?;
    if !mask_password_fields(&window, &mut image, &observation.nodes)?.is_empty() {
        let (width, height) = image.dimensions();
        observation.screenshot = Some(encode_screenshot(width, height, image.as_raw().clone())?);
    }
    if recognize {
        // A machine without a recognizer still gets its observation.
        match run_ocr_fallback(ocr, &window, image, &observation.nodes, protected_regions) {
            Ok(found) => observation.nodes.extend(found),
            Err(e) => observation.ocr_error = Some(e.code),
        }
    }
    Ok(())
}

/// How long and how often attach re-reads the tree before it calls the target
/// ready.
#[derive(Debug, Clone, Copy)]
pub struct SettlePolicy {
    pub interval_ms: u64,
    pub deadline_ms: u64,
    /// Number of consecutive equal intervals required before declaring the tree
    /// settled. Values of 0 or 1 require a single matching interval (two equal
    /// walks); 2 requires two consecutive matching intervals (three equal walks).
    pub stable_intervals: usize,
}

/// Attach waits for the target's tree to hold still across two consecutive
/// 200 ms intervals (three equal walks, strictly wider than OBSERVE_SETTLE_MS)
/// so post-launch and post-focus AX mutations finish before the first
/// observation. An attempt can run past four seconds (the deadline is checked
/// after a pause and a walk) and the broker allows its helper twelve. The host
/// (computer.AttachFocusedReady) starts attempts for ten seconds, retrying
/// `accessibility_pending`, and lets the attempt in flight at that point finish,
/// so a slow attempt ends as an answer rather than a cancelled attach.
pub const ATTACH_SETTLE: SettlePolicy = SettlePolicy {
    interval_ms: 200,
    deadline_ms: 4_000,
    stable_intervals: 2,
};

/// Attach readiness: the target's tree is read until
/// [`SettlePolicy::stable_intervals`] (at least 1) consecutive intervals of
/// [`SettlePolicy::interval_ms`] produce equal reads (same completeness, same
/// state fingerprint), and that stable read is returned. When `focus_raised` is
/// true, both reads in a matching interval must also report `foreground == true`
/// so attach does not return while post-focus activation is still in flight.
/// Tree walks only: no window enumeration, no image. A tree that is still
/// changing when [`SettlePolicy::deadline_ms`] passes is reported as
/// `accessibility_pending` (undelivered, so the host's bounded attach retry
/// applies). Completeness is part of the comparison, not a precondition: two
/// reads cut at the same node limit compare equal, and that stable read is
/// returned with `complete` false. Every walk re-checks the process and window
/// identity, so a window that changed identity fails instead of settling.
pub fn settle_attach<S: CaptureSource>(
    src: &mut S,
    window: &Window,
    policy: SettlePolicy,
    focus_raised: bool,
) -> Result<TreeRead> {
    let started = src.now_ms();
    let required = policy.stable_intervals.max(1);
    let mut consecutive_matches = 0usize;
    let mut previous = src.tree(window)?;
    loop {
        src.pause_ms(policy.interval_ms);
        let current = src.tree(window)?;
        let focus_ready = !focus_raised || (previous.foreground && current.foreground);
        if focus_ready && same_tree(&previous, &current)? {
            consecutive_matches += 1;
            if consecutive_matches >= required {
                return Ok(current);
            }
            // The tree holds still, so far: let it finish, whatever a walk costs.
            // The next comparison either ends this or starts it over.
            previous = current;
            continue;
        } else {
            consecutive_matches = 0;
        }
        // The deadline is checked only after a comparison. A tree whose walk
        // alone takes longer than the deadline is stable, not unsettled, and
        // checking first refused it on every retry without ever comparing.
        if src.now_ms().saturating_sub(started) >= policy.deadline_ms {
            // Settling follows the focus step on purpose (an unfocused window's
            // tree is not the tree that will be observed), so a refusal here
            // can come after the window was already raised. Still undelivered:
            // no input was sent; the host's bounded retry applies.
            return Err(err(
                "accessibility_pending",
                if !focus_ready {
                    "The window was not in the foreground when attach checked it, \
                     though this attempt had raised it"
                } else if focus_raised {
                    "The accessibility tree was still changing when attach checked it; \
                     the window focus had already been raised by this attempt"
                } else {
                    "The accessibility tree was still changing when attach checked it"
                },
            ));
        }
        previous = current;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::NodeHandle;
    use std::collections::VecDeque;

    fn node(path: &[u32], name: &str) -> Node {
        Node {
            id: format!("n{}", path.len()),
            role: "button".into(),
            name: name.into(),
            value: None,
            identifier: None,
            parent: None,
            bounds: None,
            enabled: true,
            editable: false,
            actions: vec![],
            handle: NodeHandle::os_path(path.to_vec()),
            ..Node::default()
        }
    }
    fn nodes(count: usize) -> Vec<Node> {
        (0..count).map(|i| node(&[i as u32], "item")).collect()
    }
    fn window() -> Window {
        Window {
            pid: 7,
            window_id: 9,
            title: "w".into(),
            process_identity: "7:1:2:/x".into(),
            bounds: Bounds {
                x: 0.0,
                y: 0.0,
                width: 100.0,
                height: 50.0,
            },
            foreground: false,
            scale: 2.0,
        }
    }
    fn shot() -> Screenshot {
        Screenshot {
            mime_type: "image/png".into(),
            base64: "AAAA".into(),
            width: 200,
            height: 100,
            delta_rect: None,
        }
    }
    fn read(count: usize) -> TreeRead {
        TreeRead {
            nodes: nodes(count),
            complete: true,
            foreground: true,
        }
    }

    /// Scripted source: every primitive is counted; the last scripted tree
    /// repeats. A walk costs `walk_cost_ms` on the fake clock.
    struct Fake {
        trees: VecDeque<TreeRead>,
        last: Option<TreeRead>,
        enumerations: usize,
        walks: usize,
        images: usize,
        pauses: Vec<u64>,
        log: Vec<String>,
        clock: u64,
        walk_cost_ms: u64,
        image_window: Window,
        shot: Screenshot,
    }
    impl Fake {
        fn new(trees: Vec<TreeRead>) -> Self {
            Self {
                trees: trees.into(),
                last: None,
                enumerations: 0,
                walks: 0,
                images: 0,
                pauses: vec![],
                log: vec![],
                clock: 1_000,
                walk_cost_ms: 0,
                image_window: window(),
                shot: shot(),
            }
        }
    }
    impl CaptureSource for Fake {
        fn window(&mut self) -> Result<Window> {
            self.log.push("window".into());
            self.enumerations += 1;
            Ok(window())
        }
        fn tree(&mut self, _window: &Window) -> Result<TreeRead> {
            self.log.push("tree".into());
            self.walks += 1;
            self.clock += self.walk_cost_ms;
            if let Some(next) = self.trees.pop_front() {
                self.last = Some(next);
            }
            Ok(self.last.clone().expect("script has a tree"))
        }
        fn image(&mut self, _window: &Window) -> Result<(Window, Screenshot)> {
            self.log.push("image".into());
            self.enumerations += 1;
            self.images += 1;
            Ok((self.image_window.clone(), self.shot.clone()))
        }
        fn now_ms(&self) -> u64 {
            self.clock
        }
        fn pause_ms(&mut self, ms: u64) {
            self.log.push(format!("pause:{ms}"));
            self.pauses.push(ms);
            self.clock += ms;
        }
    }

    #[test]
    fn observe_reads_in_exactly_this_order() {
        // The image sits between the two walks and after the pause; moving it
        // outside them, or pausing after it, breaks what masking relies on.
        let mut src = Fake::new(vec![read(20)]);
        observe_bracketed(&mut src, "7:1:2:/x").unwrap();
        assert_eq!(
            src.log,
            ["window", "tree", "pause:150", "image", "tree"],
            "window read, walk, pause, window read and image, walk"
        );
    }

    #[test]
    fn attach_settle_reads_in_exactly_this_order() {
        let mut src = Fake::new(vec![read(19), read(20), read(20)]);
        settle_attach(&mut src, &window(), POLICY, false).unwrap();
        assert_eq!(
            src.log,
            ["tree", "pause:150", "tree", "pause:150", "tree"],
            "walks only, one pause between each pair"
        );
    }

    #[test]
    fn an_unsettled_attach_after_focus_says_that_focus_had_moved() {
        let growing: Vec<_> = (1..200).map(read).collect();
        let mut src = Fake::new(growing.clone());
        let plain = settle_attach(&mut src, &window(), POLICY, false).unwrap_err();
        assert!(!plain.message.contains("focus"), "{}", plain.message);
        let mut src = Fake::new(growing);
        let raised = settle_attach(&mut src, &window(), POLICY, true).unwrap_err();
        assert_eq!(raised.code, "accessibility_pending");
        assert_eq!(raised.delivery, crate::Delivery::NotSent);
        assert!(
            raised.message.contains("already been raised"),
            "{}",
            raised.message
        );
    }

    const POLICY: SettlePolicy = SettlePolicy {
        interval_ms: 150,
        deadline_ms: 3_000,
        stable_intervals: 1,
    };

    #[test]
    fn one_observe_costs_two_enumerations_one_image_and_two_walks() {
        let mut src = Fake::new(vec![read(20)]);
        let observed = observe_bracketed(&mut src, "7:1:2:/x").unwrap();
        assert_eq!(observed.nodes.len(), 20);
        assert_eq!(src.images, 1, "an image that is not returned is not taken");
        assert_eq!(src.enumerations, 2);
        assert_eq!(src.walks, 2);
        assert_eq!(src.pauses, vec![OBSERVE_SETTLE_MS]);
        assert!(observed.timings.tree_walk_1_ms.is_some());
        assert!(observed.timings.settle_pause_ms.is_some());
        assert!(observed.timings.screenshot_capture_ms.is_some());
        assert!(observed.timings.tree_walk_2_ms.is_some());
    }

    #[test]
    fn a_tree_that_changes_across_the_image_is_refused() {
        // The recorded failure shape: 19 nodes, then 20.
        let mut src = Fake::new(vec![read(19), read(20)]);
        let failure = observe_bracketed(&mut src, "7:1:2:/x").unwrap_err();
        assert_eq!(failure.code, "observation_inconsistent");
    }

    #[test]
    fn moved_window_and_changed_scale_and_process_are_refused() {
        let mut src = Fake::new(vec![read(3)]);
        src.image_window.bounds.x += 1.0;
        assert_eq!(
            observe_bracketed(&mut src, "7:1:2:/x").unwrap_err().code,
            "observation_inconsistent"
        );
        let mut src = Fake::new(vec![read(3)]);
        src.image_window.scale = 1.0;
        assert_eq!(
            observe_bracketed(&mut src, "7:1:2:/x").unwrap_err().code,
            "observation_inconsistent"
        );
        let mut src = Fake::new(vec![read(3)]);
        assert_eq!(
            observe_bracketed(&mut src, "other").unwrap_err().code,
            "process_changed"
        );
        assert_eq!(src.images, 0, "identity is checked before any image");
    }

    #[test]
    fn attach_waits_out_a_tree_that_is_still_growing() {
        // The recorded first-observation failure: 19 nodes, then 20.
        let mut src = Fake::new(vec![read(19), read(20), read(20)]);
        let ready = settle_attach(&mut src, &window(), POLICY, false).unwrap();
        assert_eq!(
            ready.nodes.len(),
            20,
            "the stable tree, not the partial one"
        );
        assert_eq!(src.walks, 3);
        assert_eq!(src.images, 0, "attach settling reads trees only");
        assert_eq!(src.enumerations, 0);
    }

    #[test]
    fn attach_reports_a_tree_that_never_settles_as_pending() {
        let growing: Vec<_> = (1..200).map(read).collect();
        let mut src = Fake::new(growing);
        src.walk_cost_ms = 40;
        let failure = settle_attach(&mut src, &window(), POLICY, false).unwrap_err();
        assert_eq!(failure.code, "accessibility_pending");
        assert_eq!(failure.delivery, crate::Delivery::NotSent);
        assert!(
            src.clock - 1_000 <= POLICY.deadline_ms + POLICY.interval_ms + 40,
            "wait is bounded: {} ms",
            src.clock - 1_000
        );
    }

    #[test]
    fn attach_accepts_a_stable_tree_whose_walks_outlast_the_deadline() {
        // A slow window: each walk alone costs more than the whole deadline.
        // The tree is stable, so one comparison must still happen and pass; a
        // deadline checked before the first comparison refused this every time.
        let mut src = Fake::new(vec![read(5)]);
        src.walk_cost_ms = POLICY.deadline_ms + 500;
        let ready = settle_attach(&mut src, &window(), POLICY, false).unwrap();
        assert_eq!(ready.nodes.len(), 5);
        assert_eq!(src.walks, 2, "exactly one comparison walk");
    }

    #[test]
    fn a_slow_unsettled_tree_is_refused_after_one_comparison() {
        let growing: Vec<_> = (1..200).map(read).collect();
        let mut src = Fake::new(growing);
        src.walk_cost_ms = POLICY.deadline_ms + 500;
        let failure = settle_attach(&mut src, &window(), POLICY, false).unwrap_err();
        assert_eq!(failure.code, "accessibility_pending");
        assert_eq!(src.walks, 2, "one comparison, then the deadline");
    }

    #[test]
    fn attach_accepts_an_already_stable_tree_after_one_interval() {
        let mut src = Fake::new(vec![read(5)]);
        let ready = settle_attach(&mut src, &window(), POLICY, false).unwrap();
        assert_eq!(ready.nodes.len(), 5);
        assert_eq!(src.walks, 2);
        assert_eq!(src.pauses, vec![POLICY.interval_ms]);
    }

    #[test]
    fn attach_never_calls_a_truncated_to_complete_change_stable() {
        let mut partial = read(5);
        partial.complete = false;
        let mut src = Fake::new(vec![read(5), partial.clone(), partial]);
        let ready = settle_attach(&mut src, &window(), POLICY, false).unwrap();
        assert!(!ready.complete, "completeness comes from the stable pair");
        assert_eq!(src.walks, 3);
    }

    fn previous(count: usize) -> PreviousObservation {
        PreviousObservation {
            observation_id: "obs-1".into(),
            state: state_fingerprint(&nodes(count)).unwrap(),
            window: window(),
        }
    }

    #[test]
    fn unchanged_delta_observation_skips_settle_pause_and_screenshot() {
        let mut src = Fake::new(vec![read(20)]);
        let outcome = observe_delta(&mut src, "7:1:2:/x", Some(&previous(20))).unwrap();
        let DeltaObservation::Unchanged { window, nodes, .. } = outcome else {
            panic!("expected an unchanged answer")
        };
        assert!(window.foreground, "foreground comes from this walk");
        assert_eq!(nodes.len(), 20);
        assert_eq!(src.log, ["window", "tree"]);
        assert!(src.pauses.is_empty(), "must not sleep the settle pause");
        assert_eq!(src.images, 0, "must not take an image");
    }

    #[test]
    fn a_change_in_tree_or_window_runs_the_bracketed_capture() {
        let mut moved = previous(20);
        moved.window.bounds.x += 5.0;
        let mut rescaled = previous(20);
        rescaled.window.scale = 1.0;
        let mut retitled = previous(20);
        retitled.window.title = "other".into();
        let mut other_window = previous(20);
        other_window.window.window_id += 1;
        for previous in [
            None,
            Some(previous(19)),
            Some(moved),
            Some(rescaled),
            Some(retitled),
            Some(other_window),
        ] {
            let mut src = Fake::new(vec![read(20)]);
            let outcome = observe_delta(&mut src, "7:1:2:/x", previous.as_ref()).unwrap();
            assert!(matches!(outcome, DeltaObservation::Changed(_)));
            assert_eq!(src.log, ["window", "tree", "pause:150", "image", "tree"]);
        }
    }

    #[test]
    fn a_truncated_walk_is_never_reported_as_unchanged() {
        // Two walks cut at the same limit compare equal, but what lies past the
        // limit was not looked at.
        let mut cut = read(20);
        cut.complete = false;
        let mut src = Fake::new(vec![cut]);
        let outcome = observe_delta(&mut src, "7:1:2:/x", Some(&previous(20))).unwrap();
        assert!(matches!(outcome, DeltaObservation::Changed(_)));
    }

    #[test]
    fn observe_requested_reports_the_mode_it_ran() {
        let mut request = WorkerRequest {
            op: "observe".into(),
            window: Some(window()),
            ..WorkerRequest::default()
        };
        let full = observe_requested(&mut Fake::new(vec![read(20)]), &NoOcr, &request).unwrap();
        assert!(!full.unchanged);
        assert_eq!(full.pixels().unwrap().width, 200);
        assert_eq!(full.truncated_reason, None);

        request.previous = Some(previous(20));
        let same = observe_requested(&mut Fake::new(vec![read(20)]), &NoOcr, &request).unwrap();
        assert!(same.unchanged && same.complete);
        let timings = same.timings.unwrap();
        assert!(timings.tree_walk_1_ms.is_some());
        assert_eq!(timings.screenshot_capture_ms, None, "no image was taken");
        assert_eq!(same.delta_from_observation_id.as_deref(), Some("obs-1"));
        assert_eq!(same.captured_at_ms, 0, "no pixels were read");
        assert!(same.screenshot.is_none());

        let mut cut = read(20);
        cut.complete = false;
        let mut src = Fake::new(vec![cut]);
        src.shot = grey_shot();
        let cut = observe_requested(&mut src, &NoOcr, &request).unwrap();
        assert_eq!(cut.ocr_error.as_deref(), Some("ocr_unavailable"));
        assert_eq!(cut.truncated_reason.as_deref(), Some("node_or_depth_limit"));
    }

    struct NoOcr;
    impl OcrEngine for NoOcr {
        fn recognize(&self, _: &crate::ocr::MaskedOcrFrame) -> Result<Vec<crate::ocr::OcrTextBox>> {
            Err(err("ocr_unavailable", "none here"))
        }
    }
    /// The window at twice its size, all one grey.
    fn grey_shot() -> Screenshot {
        encode_screenshot(200, 100, [90, 90, 90, 255].repeat(200 * 100)).unwrap()
    }

    #[test]
    fn observe_semantic_costs_one_enumeration_one_walk_zero_pause_and_zero_images() {
        let mut src = Fake::new(vec![read(20)]);
        let observed = observe_semantic(&mut src, "7:1:2:/x").unwrap();
        assert_eq!(observed.nodes.len(), 20);
        assert!(observed.complete);
        assert!(observed.window.foreground);
        assert_eq!(src.log, ["window", "tree"]);
        assert_eq!(src.enumerations, 1);
        assert_eq!(src.walks, 1);
        assert_eq!(src.images, 0);
        assert!(src.pauses.is_empty());
    }

    #[test]
    fn observe_semantic_refuses_changed_process_identity_before_walking() {
        let mut src = Fake::new(vec![read(5)]);
        let err = observe_semantic(&mut src, "other").unwrap_err();
        assert_eq!(err.code, "process_changed");
        assert_eq!(src.enumerations, 1);
        assert_eq!(src.walks, 0);
        assert_eq!(src.images, 0);
        assert!(src.pauses.is_empty());
    }

    #[test]
    fn a_semantic_request_has_no_pixels_unless_the_tree_says_little() {
        let request = WorkerRequest {
            window: Some(window()),
            observe_mode: ObservationMode::Semantic,
            ..WorkerRequest::default()
        };
        let mut src = Fake::new(vec![read(20)]);
        let seen = observe_requested(&mut src, &NoOcr, &request).unwrap();
        assert_eq!(src.log, ["window", "tree"]);
        assert_eq!(seen.mode, ObservationMode::Semantic);
        assert!(seen.screenshot.is_none());
        assert!(seen.complete);
        assert_eq!(seen.nodes.len(), 20);

        let mut src = Fake::new(vec![read(1)]);
        src.shot = grey_shot();
        let seen = observe_requested(&mut src, &NoOcr, &request).unwrap();
        assert_eq!(seen.mode, ObservationMode::Bracketed);
        assert!(seen.pixels().is_some());
        assert_eq!(seen.ocr_error.as_deref(), Some("ocr_unavailable"));
    }

    #[test]
    fn password_fields_are_black_in_the_returned_image() {
        let request = WorkerRequest {
            window: Some(window()),
            ..WorkerRequest::default()
        };
        let mut tree = read(20);
        tree.nodes[3].password = true;
        tree.nodes[3].bounds = Some(Bounds {
            x: 10.0,
            y: 5.0,
            width: 20.0,
            height: 10.0,
        });
        let mut src = Fake::new(vec![tree.clone()]);
        src.shot = grey_shot();
        let seen = observe_requested(&mut src, &NoOcr, &request).unwrap();
        let image = decode_frame(seen.pixels().unwrap()).unwrap();
        // Two pixels a point, one more pixel on each side.
        for (x, y, dark) in [
            (19, 9, true),
            (40, 20, true),
            (60, 30, true),
            (18, 20, false),
            (61, 20, false),
            (40, 31, false),
        ] {
            assert_eq!(image.get_pixel(x, y)[0] == 0, dark, "pixel {x},{y}");
        }

        // A password field that is nowhere cannot be hidden.
        tree.nodes[3].bounds = None;
        let mut src = Fake::new(vec![tree]);
        src.shot = grey_shot();
        assert_eq!(
            observe_requested(&mut src, &NoOcr, &request)
                .unwrap_err()
                .code,
            "mask_bounds_missing"
        );
    }

    #[test]
    fn recognized_text_joins_a_sparse_tree_only() {
        struct Reads(std::cell::Cell<usize>);
        impl OcrEngine for Reads {
            fn recognize(
                &self,
                frame: &crate::ocr::MaskedOcrFrame,
            ) -> Result<Vec<crate::ocr::OcrTextBox>> {
                self.0.set(self.0.get() + 1);
                assert_eq!(frame.image().get_pixel(0, 0)[0], 0, "protected");
                Ok(vec![crate::ocr::OcrTextBox {
                    text: "Total".into(),
                    rect: crate::PixelRect {
                        x: 100,
                        y: 50,
                        width: 40,
                        height: 10,
                    },
                    confidence: 0.9,
                }])
            }
        }
        let request = WorkerRequest {
            window: Some(window()),
            protected_regions: vec![Bounds {
                x: 0.0,
                y: 0.0,
                width: 5.0,
                height: 5.0,
            }],
            ..WorkerRequest::default()
        };
        let engine = Reads(std::cell::Cell::new(0));
        let mut src = Fake::new(vec![read(1)]);
        src.shot = grey_shot();
        let seen = observe_requested(&mut src, &engine, &request).unwrap();
        assert_eq!(seen.nodes.len(), 2);
        assert_eq!(
            seen.nodes[1].source.as_deref(),
            Some(crate::OCR_TEXT_SOURCE)
        );
        assert_eq!(seen.ocr_error, None);

        observe_requested(&mut Fake::new(vec![read(20)]), &engine, &request).unwrap();
        assert_eq!(engine.0.get(), 1, "a tree with text needs none");
    }

    #[test]
    fn attach_requires_consecutive_stable_intervals_and_resets_on_late_mutation() {
        let strict = SettlePolicy {
            interval_ms: 200,
            deadline_ms: 4_000,
            stable_intervals: 2,
        };
        // Two identical pre-mutation reads followed by the post-launch AX
        // mutation: a single-interval policy would have returned early at 19
        // nodes, whereas stable_intervals=2 waits for three consecutive 20s.
        let mut src = Fake::new(vec![read(19), read(19), read(20), read(20), read(20)]);
        let ready = settle_attach(&mut src, &window(), strict, false).unwrap();
        assert_eq!(ready.nodes.len(), 20);
        assert_eq!(src.walks, 5);
        assert_eq!(src.pauses, vec![200, 200, 200, 200]);
    }

    #[test]
    fn a_slow_stable_tree_settles_past_the_deadline() {
        let mut src = Fake::new(vec![read(20)]);
        src.walk_cost_ms = ATTACH_SETTLE.deadline_ms + 500;
        let ready = settle_attach(&mut src, &window(), ATTACH_SETTLE, false).unwrap();
        assert_eq!(ready.nodes.len(), 20);
        assert_eq!(src.walks, 3);
    }

    #[test]
    fn attach_after_focus_waits_for_foreground_before_settling() {
        let strict = SettlePolicy {
            interval_ms: 200,
            deadline_ms: 4_000,
            stable_intervals: 2,
        };
        let mut bg = read(20);
        bg.foreground = false;
        let fg = read(20);
        let mut src = Fake::new(vec![bg.clone(), bg, fg.clone(), fg.clone(), fg]);
        let ready = settle_attach(&mut src, &window(), strict, true).unwrap();
        assert!(ready.foreground, "settled read must be foreground");
        assert_eq!(src.walks, 5);
    }
}

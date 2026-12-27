# Implicit state machines in Refresh

The first 95 entries were identified at `c43d5c40`. Entries 96–112 came from follow-up reviews. The links refer to the working tree. A single nodegroup roll exercises many of them. Each ID identifies a review unit.

## Where history changes the next action

- **Consent expires with evidence.** A yes can cause a new plan, another question or refusal. Even after a phase starts, an attachment or insights refresh can send execution back through the write guard. See [replanning after an answer](internal/change/roll_test.go), [guard checks](internal/change/engine_guard_test.go) and [stale insights](internal/change/insightsrefresh_test.go).
- **Track delivery, remote outcome and verification separately.** An unanswered submit may already have changed EKS. An acknowledged update can outlive the local wait. An update reported successful can leave a resource short of its goal or new nodes unready. See [lost replies](internal/change/roll_test.go), [polling](internal/change/wait_test.go) and [verification](internal/health/verify_test.go).
- **A pause request and a paused executor are distinct.** Resume can withdraw the request before a checkpoint. Stop can resolve a question or wake a paused worker. The last checkpoint closes the window for intervention. See [control races](internal/change/handle_test.go) and [wait clocks](internal/change/review_test.go).
- **Freshness has multiple clocks.** Watch traffic, live comparisons, pod lists, warning events and catalogue generations expire independently. A stale cache can force live reads while the underlying change continues. See [watch proofs](internal/noderoll/watchhealth_test.go) and [foreign update suppression](internal/tui/backend/idle_test.go).

## Scope and method

I screened 221 production Go files with a Go syntax tree walk and read selected files in full under cmd and internal, excluding test support and documentation tooling. I traced command entry points, then searched for mutable receivers, loops, callbacks, channels, synchronization, timers, cancellation, cached values, persistence and prior observations. A second pass checked files outside the initial inventory and compared transition boundaries with existing tests.

I counted a lifecycle when earlier events, elapsed time, retained evidence or the position of a suspended operation affect what can happen next. Some states have names such as StepStarted. Their transition rules still span multiple functions. Each link points to one entry into that logic. The tables summarize branches and omit routine error exits.

Pure classifications such as support status, AMI age, PDB arithmetic and exit-code ranking are inputs or projections. Simple formatting, counters used only for telemetry, test simulators, developer tools and the internal behavior of external libraries and services are outside the count. The review and tests cover selected interleavings. They cannot establish that the inventory is exhaustive.

## Consent and scheduling

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 1 | Reviewed plan | Request and optional expectation → validate identity → plan live → compare → accept, ask, refuse or end idle. Yes advances the comparison baseline and loops through planning. A changed rollback target, missing answerer or question limit can end the loop. | [prepare.prepare](internal/change/prepare.go#L21) |
| 2 | Warning consent | Accepted check outcomes persist per cluster. A worse finding can reopen consent. Merge accepted evidence so the same warning need not prompt on every step. A hard block stops submission. | [regate.regate](internal/change/regate.go#L52) |
| 3 | Freshness after waiting | A wait invalidates the independent run’s original busy and health evidence. Recheck remaining targets before later submits, even when policy skips the health portion of the check. | [regate.recheck](internal/change/regate.go#L146) |
| 4 | Fleet cursor | Discovery fixes the roster. Checkpoint each turn. The first can use the initial plan, later turns replan and compare locally. Preserve confirmed AMI releases, ask again or block that cluster. A stop or interrupt affects the remaining roster. | [fleet.turn](internal/change/fleet.go#L199) |
| 5 | Independent work | Dispatch a batch or walk rows. Carry earlier outcomes and unverified dependencies forward. A failed prerequisite can suppress its dependent while unrelated work proceeds. A halt leaves remaining rows unattempted. | [execute.runPhase](internal/change/execute.go#L144) |
| 6 | Concurrent rolls | Resolve decided rows → optionally take baseline → submit individually → collect started indices → wait together → verify. No-wait and empty batches bypass the join. The first started wait can consume time during later submits. | [batch.runBatch](internal/change/batch.go#L33) |
| 7 | Add-on catalogue | First lookup triggers speculative reads for anticipated version keys. Successful results populate the map. A missing or failed key can still be fetched on demand. | [enginewire.lookup](internal/change/enginewire.go#L155) |
| 8 | Catch-up before a hop | Inspect lag and unsettled targets at the live version. Roll groups that would cross the skew limit and handle required add-ons before advancing the simulated control plane. | [upgradecatchup.catchUp](internal/change/upgradecatchup.go#L24) |
| 9 | Upgrade simulation | Project catch-up and successive minor hops onto mutable planner state. Each phase advances the versions used to derive the next steps. A blocker or failed read changes what can be planned. | [upgradeplan.hop](internal/change/upgradeplan.go#L281) |
| 10 | Partial upgrade | Full plan → retain requested parts and targets → reconsider blockers and lagging prerequisites → follow-up for deferred work. A later invocation derives progress from live versions. | [upgradescope.applyScope](internal/change/upgradescope.go#L70) |
| 11 | Rollback window | Version history and time determine whether a prior target is available. Revalidate during preparation and before writes. Expiry, another rollback or changed history can invalidate earlier approval. | [rollbackeligibility.eligibility](internal/change/rollbackeligibility.go#L89) |
| 12 | Sequential phases | Idle phases skip. Work passes a checkpoint, optional confirmation, live read, rederivation and busy check. Repeat checks between steps. The first unclean outcome stops subsequent work, including after unreadable verification. | [engine.runEnginePhase](internal/change/engine.go#L107) |
| 13 | Final write guard | Read → check eligibility and conflicts → validate target and gate. Waiting for insights or renewing consent loops back to fresh evidence. A goal already met, new conflict or incompatible direction changes the action. | [engineguard.guardSubmit](internal/change/engineguard.go#L40) |
| 14 | Insights ownership | Remember prior completion → request refresh or join existing work → retry scheduled contention → reject stale completions → cache success per cluster and live version. Timeout retains refusal or stale evidence. This can run before consent. Dry runs omit it. | [insightsrefresh.refresh](internal/change/insightsrefresh.go#L120) |
| 15 | Budget clock | Start → timing → pause and debit → resume with remainder → expire or stop. Timer cancellation and elapsed-time checks both matter. | [limits.pause](internal/change/limits.go#L144) |
| 16 | Budget ownership | Independent waits receive separate budgets. Upgrade and rollback reuse a run wait across steps. Read contexts inherit an active run limit. Holds suspend applicable clocks during human input. | [run.waitBudget](internal/change/run.go#L234) |
| 17 | Run outcome | Accumulate step results and failures per cluster → reduce across clusters → account for interruption, stop and partial completion → produce status, exit and possible resume hint. Earlier successes survive later failures. | [execute.execute](internal/change/execute.go#L19) |

## Requests and observation

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 18 | Delivery evidence | Before send → definitely unsent, rejected, acknowledged with ID, or possibly running. A missing ID or lost reply at interruption can leave work in progress. Local cancellation cannot establish remote cancellation. | [step.submitted](internal/change/step.go#L78) |
| 19 | Update visibility | Unseen IDs tolerate limited initial misses. Once seen, missing has different semantics. Transient errors keep polling. Success, failure and remote cancellation close the poll. Lost visibility can end local monitoring with unknown outcome. | [wait.poll](internal/change/wait.go#L390) |
| 20 | Poll scheduler | Start with all indices open → pause → tick observers → poll each survivor → remove completed indices. On expiry finalize only outstanding polls using their last evidence. | [wait.waitUpdates](internal/change/wait.go#L307) |
| 21 | Resource convergence | Describe repeatedly until the resource predicate accepts or rejects. Retry transient failures within budget. The resource and update record have independent lifetimes. | [wait.waitSettled](internal/change/wait.go#L451) |
| 22 | Remote discovery | Inspect update IDs and descriptions for active work. Earlier candidates may require concurrent lookup. Finding an active update changes which requests may attach, skip or block. | [busy.inFlightUpdate](internal/change/busy.go#L285) |
| 23 | External change | Discover → idle, failed lookup or identified work → follow by ID or resource → check applicable target and verification → finish. No submit path. A watch can end while remote work continues. | [watch.watchUpdate](internal/change/watch.go#L84) |
| 24 | AMI race | Compare fresh status, Kubernetes version and release with the reviewed row. A newly busy group, manual image or changed release diverts the submit. Otherwise send the roll. | [batch.submitRoll](internal/change/batch.go#L161) |
| 25 | Version roll | Read → skip if already done, settle at goal, attach to compatible work or guard a new submit. Re-read after attachment. Reject foreign goals and bound repeated attachments. Verify settled nodes. | [enginenodegroup.runEngineNodegroup](internal/change/enginenodegroup.go#L42) |
| 26 | Control plane | Active at goal skips. Updating enters attachment and settlement. If still short, recheck adjacency and readiness or rollback eligibility before sending. Confirm settled version after the wait. | [controlplane.runControlPlane](internal/change/controlplane.go#L34) |
| 27 | Standalone add-on | Re-read target → skip, attach, refuse drift or check health. Consent can require another read. Submit or follow, then compare actual version, status and issues. No-wait returns early. | [addonrun.freshAddon](internal/change/addonrun.go#L109) |
| 28 | Upgrade and rollback add-ons | Wait out creation or update → reevaluate whether to keep installed version → skip, accept attachment or guard a write. Rollback rechecks compatibility when the installed version changed. | [engineaddon.runEngineAddon](internal/change/engineaddon.go#L32) |
| 29 | Scale | Fresh sizes equal the goal → skip. Unexpected drift or activity prevents overwrite. Otherwise send and wait. Bounds must match. Desired capacity may move within bounds. Bounds-only changes need no node convergence. | [scalerun.runScaleStep](internal/change/scalerun.go#L22) |
| 30 | Roll verification | Baseline → select affected groups → check active groups, new nodes and newly stuck pods → attach issues or read failures to results. A successful update can still yield a verification failure. | [rollverify.verifyRoll](internal/change/rollverify.go#L52) |
| 31 | Readiness grace | Compare current nodes with baseline → pass or retry while another interval fits → fail on remaining unready nodes. Canceled or failed reads yield unreadable evidence. | [verify.runNodesReady](internal/health/verify.go#L216) |
| 32 | Scaling notices | On each poll tick read recent failures, emit each activity ID once, retry temporary errors and stop on permanent loss or cancellation. | [observe.watchScaling](internal/change/observe.go#L101) |
| 33 | Node feed | Attach for a single observed roll → normal snapshots → five consecutive failures trigger a notice and slower retries → success resets the counter. Losing the view leaves the roll running. | [observe.observeNodes](internal/change/observe.go#L207) |

## Kubernetes observation

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 34 | Informer lifetime | Start watches → wait for initial synchronization → use caches or shut down and fall back to lists. Close releases informer resources. | [informers.startInformers](internal/noderoll/informers.go#L180) |
| 35 | Watch trust | Delivery records activity. Consuming it resets the activity flag. Ordinary stream turnover is tolerated. Hard errors or demonstrated lag latch a broken watch. | [informers.failed](internal/noderoll/informers.go#L101) |
| 36 | Freshness proof | Recent activity allows cached nodes. Silence past the proof interval triggers a live comparison by identity and resource version. Divergence forces live data. Unanswered drain reads can also force proof. | [observer.listNodes](internal/noderoll/observer.go#L149) |
| 37 | Roll identity | At attachment, derive baseline from creation time and decide whether version can distinguish replacements. Later classifications use that frozen evidence to assign on-target status. | [observer.identify](internal/noderoll/observer.go#L111) |
| 38 | Node history | Seed silently → compare by UID with name fallback → emit arrivals, phase changes and removals → replace prior set and cap history. Drain takes precedence over readiness. Nodes can return to earlier phases. | [tracker.Observe](internal/noderoll/tracker.go#L74) |
| 39 | Eviction progress | First successful count per draining name establishes the denominator. Cache subsequent lists until membership or refresh time changes. An unanswered request differs from an API refusal. | [pods.fillPodEviction](internal/noderoll/pods.go#L40) |
| 40 | Warning freshness | Cold → successful list with cap flag → reuse until drain set changes or 15 seconds elapse. Failed refresh retains prior evidence. Age and node scope still filter the display. | [warnings.fillWarnings](internal/noderoll/warnings.go#L69) |

## Handle and backend

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 41 | Run control | Preparing and running coexist with pending pause or stop intents. Resume may withdraw a pending pause or wake a paused checkpoint. Cancellation takes precedence over stop, then pause. Passing the last checkpoint removes steering options. | [handle.checkpoint](internal/change/handle.go#L463) |
| 42 | Question ownership | Open with unique ID → answer once, decline via stop or abandon on cancellation. Late answers are stale. An externally watched handle cannot be steered. | [handle.resolve](internal/change/handle.go#L448) |
| 43 | Plan projection | A plan seeds pending phases and unattempted steps. Events replace progress and step rows, start and end phases and record gates. Finish marks unreached work stopped. Replanning resets the phase projection. | [handle.event](internal/change/handle.go#L235) |
| 44 | Event retention | Progress overwrites per-step slots. Other events advance the log sequence. Trimming preserves the newest plan anchor. Readers subscribe before inspecting state to avoid missing a change. | [handle.trimLocked](internal/change/handle.go#L327) |
| 45 | Session scheduler | Initial sweep → wait for interval, coalesced refresh, targeted refetch or shutdown. Closing prevents new work and joins outstanding workers. | [backend.Run](internal/tui/backend/backend.go#L157) |
| 46 | Publication | Wait for version beyond cursor → build snapshot → return version. Mutations wake subscribers. Published rows can be reused until invalidation. | [backend.Next](internal/tui/backend/backend.go#L250) |
| 47 | Incremental fleet | Start generation → replace answering regions individually → rebuild sorted rows → finalize counts and errors. Change completion can trigger a single-cluster refresh separately. | [sweep.regionDone](internal/tui/backend/sweep.go#L51) |
| 48 | Fleet history | First sweep seeds summaries and alarms. Later sweeps compare presence, known versions and statuses. Only an answered region can prove removal. Retain skipped regions separately to suppress repeated notices. | [sweep.sayChanges](internal/tui/backend/sweep.go#L268) |
| 49 | Readiness job | Known cluster → running → report or error with end time. Suppress duplicate starts while running. A version or identity change invalidates the report. Late replies require the same job identity. | [readiness.Readiness](internal/tui/backend/readiness.go#L16) |
| 50 | Proposal ownership | Reserve an ID before reading and publish only if still newest. Start checks write permission, ID, blockers, cluster ownership and session lifetime. Success consumes the proposal and registers the handle. | [change.Start](internal/tui/backend/change.go#L225) |
| 51 | Follow and release | Register → subscribe and copy views, sequence deltas and node events → store final result → release cluster, request refresh and trim completed history. Local and external entries have separate retention. | [change.follow](internal/tui/backend/change.go#L292) |
| 52 | Foreign work | Updating cluster or group → reject stale pre-finish snapshots and duplicate watches → adopt eligible resources. A watch finding nothing suppresses rediscovery until idle expiry or evidence that updating ended. | [change.adopt](internal/tui/backend/change.go#L433) |

## Terminal interaction

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 53 | Selection and focus | First snapshot loads the model. Preserve cluster by key and change by ID across reorderings, clamp missing indices and honor deferred focus when a started change becomes visible. | [model.applyState](internal/tui/model.go#L314) |
| 54 | Input routing | Global interrupt and size checks precede modal routing. Help, picker, confirmation and planning restrict bindings. Screen transitions reset navigation state and can launch readiness. | [keys.key](internal/tui/keys.go#L304) |
| 55 | Target choice | Eligible items determine direct planning or a picker. Selection and scroll move together. Accept dispatches the chosen scope and cancel discards it. | [dialog.openPicker](internal/tui/dialog.go#L237) |
| 56 | Plan request | Start with sequence and cancel function → pending → cancel, error or confirmation. A response for a superseded request is ignored. | [model.applyProposal](internal/tui/model.go#L367) |
| 57 | Confirmation | Blocked and read-only proposals restrict actions. Start in flight suppresses duplicate submission. Failure records an error. Success closes the dialog and focuses now or on later publication. | [model.applyStarted](internal/tui/model.go#L385) |
| 58 | Answer visibility | First observation starts a delay keyed by change and question IDs. Enable yes and no only after the delay and while the handle permits answering. Removing the question removes the remembered entry. | [model.seeQuestions](internal/tui/model.go#L407) |
| 59 | Quit latch | No owned work permits immediate exit. Owned work arms a warning. Another quit while armed exits. Other input or expiry disarms it. Interrupt has a separate path. | [keys.quit](internal/tui/keys.go#L84) |
| 60 | Animation clock | Loading, active jobs, sweeps or notices demand ticks. Only one tick may be outstanding. Delivery clears the latch and advances time. A separate redraw throttle limits full repaints. | [model.scheduleTick](internal/tui/model.go#L461) |
| 61 | Notice lifetime | Set message with no deadline → establish expiry when seen → visible until expiry, dismissal or replacement. | [model.seeNotice](internal/tui/model.go#L513) |
| 62 | Log cursor | Append unseen entries while identity and sequence match. Truncation, a different change or a broken cursor rebuilds history. Out-of-order arrivals trigger sorting. | [log.update](internal/tui/log.go#L76) |
| 63 | Log playback | Live → freeze the displayed lines and time → retain through log eviction → resume. Warning-only display filters the merged history independently. | [log.newestLines](internal/tui/log.go#L111) |
| 64 | Terminal ownership | Detach stderr → start backend → run UI → snapshot unfinished work → cancel and join backend → restore once and report. Session cancellation and backend cancellation have separate lifetimes so exit reporting can inspect live work. | [ui.backendContext](internal/cmd/ui/ui.go#L206) |
| 65 | Panic recovery | First captured trace is retained. A guarded command panic can become a crash message that terminates the UI and makes the trace available after restoration. | [model.guard](internal/tui/model.go#L239) |

## Collection, concurrency and transport

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 66 | Region accounting | Queued → started → answered, inaccessible default region or failed. Cancellation can leave regions unstarted. Successful callbacks publish before the final reduction. | [sweep.Sweep](internal/fleet/sweep.go#L70) |
| 67 | Snapshot assembly | Requested branches start alongside description. Dependent reads use its outcome. Join and distinguish missing, unreadable and collected data. A fresh fetcher discards prior lookup state. | [fetch.Fetch](internal/fleet/fetch.go#L164) |
| 68 | Catalogue epochs | Background sweeps share successful release recommendations for five minutes and calendars for six hours. Rotate each generation independently at sweep boundaries. Manual refresh and targeted refetch reset discovery. Live inventory is read again. | [discovery.Next](internal/fleet/discovery.go#L30) |
| 69 | Calendar ownership | First regional request launches a read. Others wait on the same completion. Resolve live coverage or use built-in data when available. A new fetcher resets local ownership. | [support.startCalendar](internal/fleet/support.go#L61) |
| 70 | Check read sharing | First use executes a Kubernetes read. Concurrent consumers share its value or error for the check run. Accumulate attempts, responses and connection failures to determine access. | [reads.once](internal/health/reads.go#L114) |
| 71 | Health reconciliation | Skip unmet needs or dispatch checks → join → fill missing outcomes → reconcile unreadable checks against aggregate reachability. A provisional failure can change after sibling reads finish. | [health.Run](internal/health/health.go#L190) |
| 72 | Admission | Wait for capacity → launch indexed worker → release slot → join. Cancellation cuts off admission. The started count separates untouched entries from returned zero values. Region tickets share this limit across item reads. | [foreach.ForEachIn](internal/fanout/foreach.go#L35) |
| 73 | Observer lifetime | Start auxiliary observer alongside authoritative wait. Early observer exit leaves wait active. Wait completion cancels and joins observer before returning. | [alongside.RunAlongside](internal/fanout/alongside.go#L18) |
| 74 | Shared lookup | Absent → one owner with subscribers → retain success or evict failure. A canceled waiter exits independently. A live waiter can retry after owner cancellation. Panic cleanup releases waiters. | [memo.Get](internal/fanout/memo.go#L46) |
| 75 | Client reuse | Cancelable admission to lazy provider construction retries after failure and retains success. Kubernetes clients use a target key. Provider service clients use regional and policy-specific selection. | [aws.NewAWS](internal/cmdutil/aws.go#L20) |
| 76 | Attempt permit | Reserve before initialization → hand off to first attempt → release. Early exit releases unused reservation. Retry attempts acquire again. Admission failure before send supplies delivery evidence. | [limit.first](internal/awsx/limit.go#L88) |
| 77 | Retry policy | Choose standard, sweep or single-attempt poll policy. Retryable failures consume attempts and trigger bounded jitter. Permanent errors or exhausted attempts return control. Poll retries belong to the outer loop. | [retry.newRetryer](internal/awsx/retry.go#L66) |
| 78 | Body watchdog | Arm timer around reads, stop on return and release on close. A stall cancels the request with a distinct cause translated to a retryable timeout. | [stall.Read](internal/awsx/stall.go#L90) |
| 79 | AWS cursor | Accumulate pages and remember tokens. Empty token completes. Repeated token, cancellation or read error aborts. | [paging.ListAll](internal/awsx/paging.go#L15) |
| 80 | Kubernetes cursor | Consume list pages with continuation tokens while carrying node-scoped counts. Stop at exhaustion or error. Warning event collection also imposes a page cap. | [kube.countPods](internal/fleet/kube.go#L114) |

## CLI, files and streaming

| ID | Lifecycle | Transitions and guards | Entry point |
|---|---|---|---|
| 81 | Signal ownership | Install handlers → first signal restores default handling and cancels the run → subsequent signal can terminate directly. Normal cleanup also releases handlers. | [main.notifyContext](cmd/refresh/main.go#L194) |
| 82 | Command initialization | Parsed flags retain explicit-set state. Fill eligible values from environment, validate, install global options and route logs. Execution cleanup restores logging. | [root.complete](internal/cmd/root/root.go#L258) |
| 83 | Watch frames | Draw into buffers → publish nonempty frame and notes → wait and redraw on success or incomplete data. Other errors end the loop. A user stop has a distinct exit path. | [watch.Watch](internal/cmdutil/watch.go#L69) |
| 84 | Input race | Read one line without consuming the next answer. Completion competes with context cancellation. Buffered delivery lets a late reader finish after caller exit. | [prompt.ReadLine](internal/cmdutil/prompt.go#L21) |
| 85 | Prompt handoff | Render change events → pause for a question → resume on return even on error → close renderer before printing the result. Failure before a plan follows a separate output path. | [changecmd.RunChange](internal/cmd/changecmd/changecmd.go#L203) |
| 86 | Output suppression | Plan establishes naming context. Remember rendered step lines and last poll status, error and time. Suppress duplicates until change or heartbeat. Final polls use result reporting. | [renderer.poll](internal/cmd/changecmd/renderer.go#L188) |
| 87 | Roll display | First frame estimates old capacity. A live panel holds ordinary lines and collects notices. Taking it down flushes held output. Plain output deduplicates and rate-limits frames. | [rollrenderer.draw](internal/cmd/changecmd/rollrenderer.go#L136) |
| 88 | Sweep display | Accumulate region callbacks → redraw all rows or fall back to a status line when space runs out → clear before final output. | [progress.Add](internal/cmd/fleetcmd/progress.go#L50) |
| 89 | Terminal footprint | Empty → remember wrapped row count → erase previous footprint on replacement or clear. Size determines whether a new frame fits. | [live.Draw](internal/view/live.go#L32) |
| 90 | Context history | Add or replace named entries. Switching to a different context records the old one. Dash swaps current and previous. Removal clears matching pointers. Environment override affects lookup separately. | [contexts.Use](internal/contexts/contexts.go#L168) |
| 91 | File publication | Create temporary file → write → close → rename into place. Failed writes, close or rename trigger cleanup. Missing or empty input loads as initial state. | [contexts.Save](internal/contexts/contexts.go#L103) |
| 92 | Release check | Cold or 24-hour stale → fetch → record tag and time. Offline failure also advances the throttle while retaining an old or empty tag. Cancellation leaves the failed attempt unrecorded. | [updatecheck.LatestTag](internal/updatecheck/updatecheck.go#L83) |
| 93 | Release notes | Collect eligible dated releases → fetch once when needed → use fetched notes or retain fallback output with warnings. Per-target highlights stop at the display cap. | [aminotes.collect](internal/fleet/aminotes/aminotes.go#L106) |
| 94 | Profile scanner | Section headers change which profile receives subsequent keys. Invalid or ignored sections suppress assignments. SSO keys latch the section’s SSO flag. | [profiles.scanProfiles](internal/awsx/profiles.go#L127) |
| 95 | Document scanner | Descend through fields and arrays in a marshaled document. Keep the enclosing field for diagnostics even after string elements. Reject null values. | [encode.checkNoNull](internal/apidoc/encode.go#L102) |

## Additional lifecycles found during repair

| ID | Lifecycle | Transition rule | Entry point |
| --- | --- | --- | --- |
| 96 | Phase consent scope | The pre-question read can remove work. A subsequent read can narrow the approved set again. It cannot bring an omitted target back into the phase. | [engine.confirmPhase](internal/change/engine.go#L393) |
| 97 | Step reporting | A new step resets deferred reports and previously emitted busy notices. Its result precedes the verification events held for it. | [run.startStep](internal/change/run.go#L144) |
| 98 | History completeness | List IDs → describe each → publish only a complete history. A missing status or mismatched update ID invalidates the history. Future upgrade times and tied rollback times cannot establish eligibility. Cancellation between descriptions leaves it unattempted. | [updates.fetchUpdates](internal/fleet/updates.go#L99) |
| 99 | Readiness assessment | Snapshot, insights and metrics join before assessment. An open rollback window adds a second insights read. A failed primary description ends the job. | [readinessreport.CheckReadiness](internal/health/readinessreport.go#L46) |
| 100 | Quota evidence | Join the quota, usage and instance types. A missing or future sample requires inventory. A stale sample triggers a recount and remains a fallback if the recount fails. | [quotas.runQuotas](internal/health/quotas.go#L203) |
| 101 | Inventory recount | Carry type counts across pages, query missing types, accumulate usage and stop early after crossing the quota. A failed page discards the partial count. | [quotas.instanceUsage](internal/health/quotas.go#L370) |
| 102 | Metric assembly | Interleaved query IDs have independent sample sequences. Preserve page order within each before computing sums, maxima and means. | [controlplane.mergeMetricPages](internal/health/controlplane.go#L233) |
| 103 | CPU batch completion | Split requests by query limit. Each chunk must run and succeed before its observations can contribute to the cluster verdict. | [capacity.instanceCPU](internal/health/capacity.go#L79) |
| 104 | Compute discovery | Probe two EC2 ownership conventions. Follow empty pages until a match, exhaustion or failure. One match suffices. Without one, preserve the first error. | [fetch.karpenterInstances](internal/fleet/fetch.go#L326) |
| 105 | Kubernetes context selection | Resolve one configuration snapshot. Try the named context or matching servers in order. Build from that same snapshot, then cache a successful client by target. | [client.fromKubeconfig](internal/kube/client.go#L264) |
| 106 | Change history retention | Completed local changes and external watches have independent retention counts. Running entries survive both limits. An idle watch drops out immediately. | [change.trimLocked](internal/tui/backend/change.go#L402) |
| 107 | Targeted refresh | Completion queues a cluster read. The scheduler drops the old catalogue generation, replaces a still-present row on success and retains the prior row on failure. The periodic deadline stays fixed. | [sweep.refetchCluster](internal/tui/backend/sweep.go#L184) |
| 108 | Command context selection | Resolve the active context once per command after a successful read. Reuse the same selection for target, region and profile. Failed reads remain retryable. | [context.ActiveContext](internal/cmdutil/context.go#L19) |
| 109 | Interactive context selection | Display saved targets, wait for a choice, reload and validate the chosen entry. Preserve unrelated edits and refuse a changed target. | [use.run](internal/cmd/contextcmd/use.go#L78) |
| 110 | Refresh scheduling | Arbitrate cancellation, periodic deadlines, manual refresh and targeted work. Queue overflow requests a full refresh that subsumes queued rows. | [backend.nextWork](internal/tui/backend/backend.go#L196) |
| 111 | Shutdown admission | Close admission under the backend lock and consult live handles for completions awaiting publication. Join pending work before returning. | [change.BeginShutdown](internal/tui/backend/change.go#L506) |
| 112 | Nodegroup enrichment | Describe groups before selecting template and release reads. Join those reads with group membership, then select instance reads. Preserve independent evidence when a source fails. | [nodegroups.fetchAMIs](internal/fleet/nodegroups.go#L198) |

## Repair and verification record

The review kept existing decision tables, single-owner loops and one-shot synchronization where they already expressed the transitions. The following groups identify changes and the tests that exercise their boundaries. Some tests predate this review.

| IDs | Result | Checks |
| --- | --- | --- |
| 1–3, 13, 27–28, 96 | Explicit planning outcomes, renewed busy checks after consent and phase scope limited to approved work. | [Engine cases](internal/change/engine_model_test.go), [guard tests](internal/change/engine_guard_test.go) |
| 4–12, 14, 17, 97–98 | Preserved deterministic planning and batch sequencing. Corrected deadline reporting, stale insights, incomplete history and missing-target handling. | [Scope and rollback](internal/change/planner_model_test.go), [fleet](internal/change/fleet_test.go), [engine](internal/change/engine_model_test.go) |
| 15–16, 18–26, 29–31 | Named clock, delivery and poll states. Separated remote outcomes, canceled reads and verification failures. | [Clock model](internal/change/budget_model_test.go), [polling](internal/change/wait_test.go), [mixed access](internal/health/access_lifecycle_test.go) |
| 32–40 | Watch trust and recovery, node replacement, eviction baselines and warning freshness. | [Lifecycle tests](internal/noderoll/lifecycle_test.go), [watch tests](internal/noderoll/watchhealth_test.go) |
| 41–44 | Exclusive control intent, atomic view and log reads, reset projections on replanning. | [Control model](internal/change/handle_model_test.go), [handle tests](internal/change/handle_test.go) |
| 45–52, 106–107 | Guarded publication, session cancellation, resource claims, feed history and stale readiness jobs. | [Admission and completion](internal/tui/backend/admission_model_test.go), [history](internal/tui/backend/history_test.go), [publication](internal/tui/backend/publication_test.go) |
| 53–65 | Centralized modal routing, gated answers on visible prompts, retained frozen history and joined the backend before restoring the terminal. | [Gate ordering](internal/tui/modal_model_test.go), [UI transitions](internal/tui/transitions_test.go) |
| 66–71, 99–104 | Preserved region and calendar ownership, reset caches on clock reversal, counted pending-pod answers and combined paginated metrics. | [Metric cases](internal/health/metrics_lifecycle_test.go), [reachability](internal/health/access_lifecycle_test.go), [updates](internal/fleet/updates_test.go) |
| 72–80, 105 | Canceled admission and lookup, observer cleanup on panic, body watchdog and cursor termination. Existing retry policies and permit handoff remain in place. | [Observer](internal/fanout/alongside_test.go), [memo](internal/fanout/memo_test.go), [timeouts](internal/awsx/stall_test.go), [cursor](internal/fleet/pod_cursor_test.go), [client](internal/kube/client_test.go) |
| 81–89 | Joined signal cleanup, delayed output settings until validation, guarded prompt and watch writes, isolated renderer history by update and cleared stale footprints. | [Inputs](internal/cmdutil/input_lifecycle_test.go), [poll rendering](internal/cmd/changecmd/poll_lifecycle_test.go) |
| 90–95 | Rejected ambiguous configuration, shared atomic publication, rejected future cache times, empty release evidence and incomplete profile scans. Document errors retain field context. | [Contexts](internal/contexts/contexts_test.go), [rename failure](internal/atomicfile/write_test.go), [cache](internal/updatecheck/fresh_test.go), [document](internal/apidoc/field_test.go) |
| 108–109 | Kept target selection consistent across a file edit and revalidated interactive choices. Concurrent writes after revalidation still use last-writer-wins semantics. | [Selection](internal/cmdutil/selection_test.go), [picker](internal/cmd/contextcmd/picker_test.go) |
| 110–111 | Coalesced refreshes and closed admission before shutdown. Checked completion before the follower publishes. | [Scheduler](internal/tui/backend/scheduler_model_test.go), [shutdown](internal/tui/backend/admission_model_test.go) |
| 112 | Retained the existing two-stage lookup and independent failure states. | [AMI and instance failures](internal/fleet/nodegroups_test.go) |

The follow-up models cover 25 paired roll outcomes, eight regional discovery cases, eight remote update sets and 12 cancellation cases in [fleet execution](internal/change/fleet_model_test.go). Additional models check 325 [scheduler histories](internal/tui/backend/scheduler_model_test.go), 729 [watch histories](internal/noderoll/recovery_model_test.go) and 1,296 [cache histories](internal/fleet/discovery_model_test.go). Regression tests exercise pause across verification and interrupted file publication.

[Publication checks](internal/change/publication_model_test.go) cover eight combinations of fleet membership and stop intent, 64 pairs of phase outcomes and all six orders of two publishers with two events each. The active view uses the last announced plan. At completion it publishes the executed plan and final rows together. A stop before the last cluster remains available even when the initial plan had no work there.

[Process exit](internal/atomicfile/crash_test.go) interrupts a child during a partial write and checks the next publication. An abrupt exit can leave a private temporary file. [Concurrent saves](internal/contexts/publication_test.go) must expose one complete revision. [Update identity](internal/awsx/update_test.go) checks partial, mismatched and future status responses. [Stalled requests](internal/awsx/stall_test.go) exercise retry limits after missing headers and partial bodies.

Run `go test -race ./...` for the full local suite. The bounded models exercise short control histories, nested clock holds, all 128 combinations of seven proposal guards, six UI event orderings, and finite planner and engine inputs. They assume the test fixtures and modeled API responses. They do not prove arbitrary goroutine schedules, service behavior or unbounded histories.

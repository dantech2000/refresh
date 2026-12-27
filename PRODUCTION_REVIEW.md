# Production source review

## Remediation

The nine release findings below describe the reviewed baseline. The inventory and line references record that snapshot. Source lines have moved during remediation.

- Empty change selectors now fail during parsing. Numeric context choices reject ambiguous matches. See [CLI tests](internal/cmd/root/root_test.go).
- The change engine rechecks consent, resource identity, completion, fleet plans and add-on compatibility. It preserves outcome information on cancellation and replan failures. See [transition tests](internal/change/review_model_test.go).
- Health checks account for missing inventory, invalid versions, partial drain scope, failed telemetry and disappearing replacement nodes. See [missing evidence](internal/health/review_test.go) and [roll verification](internal/health/verify_test.go).
- In-cluster selection through a service IP now requires both the cluster name and its EKS endpoint. See [configuration](docs/concepts/configuration.md).
- Documentation cleanup requires an ownership marker. Existing unmarked stale pages need manual inspection.
- Display changes cover unread counts, question visibility, roll progress, duplicate output keys, warning namespaces and external terminal text.

The transition tests explore bounded scenarios. They do not prove all possible interleavings or validate AWS behavior in a live environment.

## Follow-up review

The follow-up covered delivery after lost responses, re-created nodegroups on independent rolls and scales, deadline expiry during watch verification, missing capacity after a roll, add-on completion and compatibility, and filter argument boundaries. The regression tests include [change models](internal/change/review_model_test.go), [lost responses](internal/change/roll_test.go), [capacity checks](internal/health/verify_test.go) and [shutdown reporting](internal/cmd/ui/unfinished_test.go).

Add-on phase and sequence prompts explicitly request permission to update the named add-ons. The control-plane attachment prompt asks only to wait and needs separate consent to submit. A roll already underway when observation starts may include replacement nodes in its baseline.

## Scope and evidence

The union of the first-party Go files selected by `CGO_ENABLED=0 go list -deps ./cmd/refresh` for Linux, macOS and Windows on amd64 and arm64 contains 223 files. The review covered each file from its first through its last line, including both platform-specific stderr implementations and the compiled documentation generator. The change engine received a separate review of 53 files. The inventory below records the conclusions for all files and a short SHA-256 fingerprint of each reviewed source. Tests, development utilities, external dependencies, release infrastructure and non-executable archive content are outside this production-source inventory.

This is a structured source review with selected offline reproductions. It does not establish a mathematical proof or exercise a live cluster. The probes used a locally built binary with isolated configuration and temporary Go test overlays. They observed behavior in this snapshot. They are not permanent regression tests. No release action was performed.

## Original release findings

1. **Explicit empty arguments can broaden a change.** [Upgrade flags](internal/cmd/cluster/upgrade.go#L127), [part parsing](internal/change/upgradeparts.go#L27), [add-on validation](internal/cmd/addon/update.go#L125). In an isolated configuration, both `cluster upgrade example --only='' --nodegroup='' --to 1.34 --dry-run` and `addon update coredns --cluster example --version='' --dry-run` reached the intentionally missing AWS profile. Empty slices get default scope and an empty version selects latest. Reject explicit empties at flag parsing, including exclusions and repeated values. Test that malformed selections make zero provider calls.
2. **A wait confirmation can lead to a new write.** [Question](internal/change/engine.go#L497), [attachment](internal/change/controlplane.go#L156). The question only asks to wait. If the existing update ends short of the goal, the function clears the ID and allows a guarded submit. Reconfirm the new action or disclose the fallback before consent. Test unrelated, failed and cancelled updates with a declined follow-up.
3. **Replaced nodegroups bypass AMI eligibility.** [Final guard](internal/change/engineguard.go#L277). An offline probe with an ACTIVE CUSTOM group at 1.33, a 1.34 control plane and skipped health checks returned gateProceed. Reapply CUSTOM and AL2 eligibility independently of health policy and bind the new read to the planned resource. Test replacement during pause with health checks both enabled and skipped.
4. **A version match can finish an unsettled phase.** [Rederivation](internal/change/engine.go#L294), [early return](internal/change/engine.go#L158). A probe of UPDATING at the target returned Skip. With no work left the phase returns before phaseBusy. Require ACTIVE for completion, follow an in-flight transition and block failed or deleting states. Test the last phase as well as a phase followed by more work.
5. **The first fleet checkpoint can resume with stale approval.** [Checkpoint](internal/change/fleet.go#L221), [submission](internal/change/batch.go#L161). The first member skips the replan applied to later members. Describing the target group does not detect changes to other resources or the cluster-wide gate. Replan after a pause and exercise a cluster that became busy while paused.
6. **A newer add-on can be incompatible.** [Planner](internal/change/upgradesteps.go#L124), [last check](internal/change/engineguard.go#L188). An installed version newer than the highest compatible catalogue entry gets AlreadyAtTarget without a membership test. The final control-plane check does not establish compatibility again after drift. Require membership or report a manual blocker. Test a newer unlisted version and a replacement after consent without silently downgrading either.
7. **Unknown data can pass readiness and drain checks.** [Skew](internal/health/readiness.go#L135), [hop checks](internal/change/upgradereadiness.go#L74), [drain scope](internal/health/pdbs.go#L242). A probe with failed nodegroup and add-on lists returned Pass and claimed every add-on was latest. A collected group with unknown scaling returned a known desired size of zero. A match for one target also scopes the pod check even if other targets are missing. Require positive evidence for each requested comparison and each empty target. Report incomplete evidence or use a conservative whole-cluster check.
8. **Kubernetes observations can come from a different cluster.** [In-cluster selection](internal/kube/client.go#L314). Name-only override accepts two same-named clusters in different regions even when the endpoint differs. Bind the override to a unique cluster identity or explicitly report access as unverified. Exercise two regions with the same name and different endpoints. This concerns where health and verification reads go.
9. **Generated documentation cleanup removes unrelated content.** [Cleanup](internal/cmd/gendocs/gendocs.go#L130). Running gen-docs in a scratch directory deleted a handwritten refresh_custom.md. Track generated filenames or use an ownership marker. Verify that stale generated pages disappear while handwritten pages survive.

## Additional findings from the original review

- **Context selection.** [Picker](internal/cmd/contextcmd/use.go#L155). With contexts named 2 and a, entering 2 selected a in an isolated run. The prompt accepts names and indices. Disambiguate conflicting choices before updating the active context.
- **Incomplete telemetry.** [Metric pages](internal/health/controlplane.go#L233) preserve only the last status and consumers ignore query errors. Distinguish failed series from legitimately absent samples. [Workload checks](internal/health/workloads.go#L115) should also distinguish an empty phase or missing container status from healthy evidence.
- **Post-roll evidence.** [Verification](internal/health/verify.go#L215) can pass after the only unready replacement disappears. [Roll panel](internal/view/roll.go#L66) can show every desired node replaced with zero ready. Check for expected nonzero capacity, and distinguish removal from replacement, allowing intentional zero capacity.
- **Result consistency.** [Replanning](internal/change/prepare.go#L222) can omit clusters or leave their statuses empty on errors. [Add-on confirmation](internal/change/addonrun.go#L196) can lose cancellation during the final describe. [Shutdown](internal/cmd/ui/ui.go#L283) can say a step did not start while the request is unacknowledged. Test serialized results on cancellation before, during and after submission, preserving uncertainty about delivery.
- **Fleet display.** [Resource cells](internal/tui/fleet.go#L237) rendered one unread add-on as current and attributed the unknown count to nodegroups in a probe. Count unique stale groups and carry read state into each column. [Insights](internal/tui/cluster.go#L150) also reports every insight passing for a successful empty list.
- **Question visibility.** [Question timing](internal/tui/model.go#L407) starts the delay for every open question, including those hidden on other screens. Start the delay when the specific question becomes visible and reset it on focus changes. Include region prominently in confirmation for duplicate names.
- **Identity in output.** [Section names](internal/view/change.go#L127) omit region and [plain keys](internal/view/description.go#L182) fold case. Distinct clusters can emit the same keys. [Warning deduplication](internal/noderoll/warnings.go#L137) omits namespace. Preserve identity in both cases.
- **Terminal text.** [Rendering](internal/tui/draw.go#L150) and [release highlights](internal/fleet/aminotes/aminotes.go#L172) accept external control characters. Escape controls in external strings before measuring and styling, preserving intentional formatting only.

The inventory also records lower-confidence risks, intentional trade-offs and local contracts. A note about an assumption is not a reproduced defect. In particular, the change review ruled out its initial rollback zero-version concern after checking atLeast.

## File inventory

Reviewed 223 files and 42,518 lines. Line numbers refer to this working tree.

### cmd/refresh

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [main.go](cmd/refresh/main.go#L1) | 209 | `9e1df02b5e05` | Signal handler restores defaults before cancellation and joins on exit. |

### internal/apidoc

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [addon.go](internal/apidoc/addon.go#L1) | 86 | `83ea524e2a6d` | Optional latest comparison preserves unknown and false. |
| [apidoc.go](internal/apidoc/apidoc.go#L1) | 119 | `486b6ffd03b7` | Document registry and Kind mappings agree for 12 types. |
| [change.go](internal/apidoc/change.go#L1) | 396 | `4cec479e2323` | Plan and result identities include hop. Attached comment misses no-wait case. |
| [cluster.go](internal/apidoc/cluster.go#L1) | 175 | `48097213d4b9` | Cluster fields separate optional support and partial inventory. |
| [encode.go](internal/apidoc/encode.go#L1) | 148 | `f320268908da` | Object guard and nested null scanner precede header insertion. |
| [failure.go](internal/apidoc/failure.go#L1) | 183 | `89b53ad01642` | SortFailures lacks a tie-break on AWSErrorCode. |
| [health.go](internal/apidoc/health.go#L1) | 80 | `359f471a78b9` | Unreadable remains distinct from skipped and blocking failure. |
| [nodegroup.go](internal/apidoc/nodegroup.go#L1) | 133 | `4f980ba9ffe3` | Scaling and readiness preserve explicit zero via pointers. |
| [status.go](internal/apidoc/status.go#L1) | 74 | `158a7707549f` | Service statuses remain open sets. |
| [upgradecheck.go](internal/apidoc/upgradecheck.go#L1) | 186 | `241edd8f1e9d` | Unknown insights count separately and unread evaluation stays optional. |
| [version.go](internal/apidoc/version.go#L1) | 11 | `832268051fa1` | Version omits absent build metadata. |

### internal/atomicfile

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [write.go](internal/atomicfile/write.go#L1) | 34 | `a0e26db87d2b` | Same-directory rename follows close. Abrupt termination may leave a temp file. |

### internal/awsx

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [class.go](internal/awsx/class.go#L1) | 139 | `81182a5fe8fc` | Not-sent and caller cancellation take precedence over transport errors. |
| [classify.go](internal/awsx/classify.go#L1) | 142 | `57b2017b3afe` | Unknown nonempty API codes bypass HTTP 429 fallback in IsThrottling. |
| [clients.go](internal/awsx/clients.go#L1) | 196 | `290b0b185de2` | Client keys separate region and retry policy while sharing the regional limiter. |
| [config.go](internal/awsx/config.go#L1) | 403 | `00351ef75964` | Explicit flags bypass conflicts. Credential hint uses an uncancelable second retrieval. |
| [cursor.go](internal/awsx/cursor.go#L1) | 31 | `ccbe093068f5` | Cursor rejects a token seen anywhere in the chain. |
| [doc.go](internal/awsx/doc.go#L1) | 6 | `a4b4268b7d07` | Package boundary excludes internal dependencies. |
| [errors.go](internal/awsx/errors.go#L1) | 657 | `09cdb4cc0a96` | IMDS and SSO diagnostics preserve original error. Nested operation search follows a single branch. |
| [identity.go](internal/awsx/identity.go#L1) | 58 | `a1d450f965cf` | Credential failures are marked once before operation retries. |
| [limit.go](internal/awsx/limit.go#L1) | 118 | `199e82133e20` | First permit transfers to attempt middleware and releases on preflight failure. |
| [log.go](internal/awsx/log.go#L1) | 48 | `9ce7dce04d7f` | Attempt timing runs only with debug logging. |
| [names.go](internal/awsx/names.go#L1) | 73 | `c1c55edafa0a` | Name shape is ASCII and diagnostics truncate by rune. |
| [paging.go](internal/awsx/paging.go#L1) | 46 | `d5d17e649d29` | List drops partial pages on token cycles or cancellation. |
| [permissions.go](internal/awsx/permissions.go#L1) | 76 | `71fe44da19d9` | DescribeUpdate permission hint omits UI watch and busy-target reads under no-wait. |
| [profiles.go](internal/awsx/profiles.go#L1) | 171 | `66d144a1750b` | Section changes reset profile index and scanner failure discards partial profiles. |
| [region.go](internal/awsx/region.go#L1) | 48 | `e212d1fe2740` | Endpoint diagnostics require an AWS DNS suffix and NXDOMAIN. |
| [retry.go](internal/awsx/retry.go#L1) | 227 | `7aea56ca0be2` | Checked polling against SDK retry rules and transport cancellation precedence. |
| [stall.go](internal/awsx/stall.go#L1) | 110 | `5293923e5998` | Idle watchdog runs only during reads and distinguishes timeout from close. |
| [timings.go](internal/awsx/timings.go#L1) | 133 | `8ace5fa01af2` | Histogram bins clamp high durations and aggregates are mutex protected. |
| [update.go](internal/awsx/update.go#L1) | 9 | `dd32b7443f39` | Update identity and nonempty status required for evidence. |

### internal/build

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [build.go](internal/build/build.go#L1) | 70 | `1aa38c4007fd` | Linker stamps win over VCS fallback and short hashes are bounded. |

### internal/change

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [addon.go](internal/change/addon.go#L1) | 303 | `e48bc596b94d` | Validation separates pinned targets, all targets, and named targets. A missing catalogue blocks work. **Risk** The standalone decision table accepts a collected item with empty installed version or unrecognized status as a potential submit. This depends on the fetch layer rejecting partial answers. |
| [addonorder.go](internal/change/addonorder.go#L1) | 162 | `12394e86cebf` | Dependency ordering, reverse-order notices, and no-wait rejection are deliberately sensitive to user ordering. The hard-coded graph is acyclic. Its hypothetical cycle fallback emits the cyclic nodes anyway. |
| [addonrun.go](internal/change/addonrun.go#L1) | 234 | `918d7067038b` | Fresh submission pins the source version and repeats the busy rule after consent. **Finding** Cancellation during the final describe after a successful update lands in confirmAddon as an unreadable check. The last step has no subsequent interrupt check, so an interrupt can become Incomplete. The same path leaves successful remote work intact, which is correct. |
| [ask.go](internal/change/ask.go#L1) | 94 | `808230c16925` | Context ending takes precedence over hook responses. A deadline during a checkpoint now records a failed stop. Both hook types release held budgets on normal return. |
| [availability.go](internal/change/availability.go#L1) | 24 | `a177cb67d590` | Empty selection and failed EC2 advice suppress notices. Neither path changes admission. |
| [batch.go](internal/change/batch.go#L1) | 274 | `519ca085e929` | Submission is sequential, observation concurrent, and verification suppressed for untracked requests. An accepted update keeps an independent wait even after the read budget ends. No new defect in the shared poll indexing. |
| [busy.go](internal/change/busy.go#L1) | 368 | `eb90de1fed2b` | Uncollected list groups block admission and update IDs are checked before adoption. **Finding** busyTarget combines fresh status with cp.targetStatus from the original plan. An add-on changing from the plan version to a different version can be reported as updating to the old version. Also lookupInFlight collapses cancellation to unknownUpdate. |
| [change.go](internal/change/change.go#L1) | 299 | `da81a2d48840` | Dry runs pass no insights refresher and plans use a fresh fetcher. Requests carry slices, pointers, and select callbacks by reference. Callers must keep those stable while a run is active. |
| [command.go](internal/change/command.go#L1) | 182 | `6f15130132a1` | Follow-up strings quote individual values, preserving scope and exclusions in ordinary requests. **Risk** Roll filter text is appended verbatim and requires prequoted input. FollowUpFor embeds the profile in Prefix but leaves FollowUp.Profile empty for AWS CLI advice unless a caller fills it separately. |
| [controlplane.go](internal/change/controlplane.go#L1) | 209 | `497a2c1f2705` | A submitted update requires an ACTIVE resource and directionally satisfied version. **Finding** An attachment may become an owned submit after an unrelated or failed update. When the user confirmed a question phrased only as waiting for the running control-plane change, this fallback does extra work without fresh consent. |
| [diff.go](internal/change/diff.go#L1) | 290 | `f166aa276266` | Added, removed, now-busy and previously-confirmed actions are distinguished by StepRef and effect. Attach changing to Submit needs consent at replan, which contrasts with the in-run fallback in controlplane.go. |
| [document.go](internal/change/document.go#L1) | 119 | `faad250a9ce1` | Plan and run documents preserve step order and sorted failures. **Finding** A replan that ends via unplanned with a prior plan can leave a Run document with empty per-cluster statuses, or no clusters on a non-context error. See prepare.go. |
| [engine.go](internal/change/engine.go#L1) | 646 | `866e0d761d09` | Work never expands beyond names confirmed by a phase question. **Findings** rederiveControlPlane treats target version alone as completion. UPDATING, FAILED or DELETING at the goal bypasses phaseBusy via the no-work path. This conflicts with the ACTIVE check in runControlPlane. resumeHint counts a StepSucceeded with VerifyIssue as completed. phaseText describes a control-plane Attach as waiting only. |
| [engineaddon.go](internal/change/engineaddon.go#L1) | 121 | `9b8a06a93d97` | Rechecks compatible alternate versions on rollback and confirms a settled attachment. The final owned request delegates to confirmAddon, sharing the cancellation issue from addonrun.go. |
| [engineguard.go](internal/change/engineguard.go#L1) | 336 | `34114d23d209` | Plans and checks reread the cluster after a warning or insight wait. **Finding** guardNodegroup never checks AMIType on the final read. A target replaced with a CUSTOM nodegroup of the same name and version can reach submitEngineRoll. This circumvents the planner's manual-only custom-AMI rule. |
| [enginenodegroup.go](internal/change/enginenodegroup.go#L1) | 217 | `ed0b7f4a3abf` | Attachment rounds are bounded. An at-goal update must match a known version update. A planned Verify or Attach can turn into a submit on drift, and the last guard is responsible for safety. Its AMI gap also affects these transitions. |
| [enginewire.go](internal/change/enginewire.go#L1) | 421 | `af308d120a73` | Only successful catalogue reads are cached, keyed by add-on and version. A refresh triggers a fresh snapshot. **Risk** If the control-plane version changes during the first refresh, upgradeInsights may start a second refresh in the planner, after that snapshot, without rereading before preview. Guard checks still protect owned requests. |
| [events.go](internal/change/events.go#L1) | 144 | `80d69a5bbca6` | Events carry borrowed pointers. A consumer retaining a verdict, plan, or result after callback return must copy it. The handle does, but the hooks documentation could make this ownership explicit. |
| [execute.go](internal/change/execute.go#L1) | 267 | `fc1f0baa80b9` | Aggregate interrupt wins over stop. A clean checkpoint stop makes the whole run Stopped, but the cluster of all NotAttempted steps can still say NothingToDo. |
| [expect.go](internal/change/expect.go#L1) | 161 | `bd3b9a623759` | Policy and parameters are compared by value. Roll Select compares Text, trusting the predicate implementation. A mutable shared request can change both sides of this comparison. |
| [fleet.go](internal/change/fleet.go#L1) | 334 | `6970277f05f7` | Discovery de-duplicates clusters and regions, preserves discovery failures and gives clusters fresh budgets. **Risk** The first fleet member skips replanning after a potentially long checkpoint. The per-submit guard must therefore cover all mutable safety gates. |
| [handle.go](internal/change/handle.go#L1) | 699 | `b5eefa82d3ae` | Mutex and per-question channels enforce one-winner answers. Resume followed by Pause cannot strand its checkpoint. **Risks** A phase losing last work on confirmation can leave controls enabled after its actual last checkpoint. A fleet can show stale rows until finish. Log trimming preserves PlanReady but can drop subsequent lifecycle entries despite the maxLog comment. |
| [insightsrefresh.go](internal/change/insightsrefresh.go#L1) | 363 | `9739e68be1af` | Bounded polling distinguishes scheduled refusals, stale refreshes and new completions. **Risk** before discards an in-progress refresh timestamp. If a new start succeeds after that refresh completes and the next read shows that completion, it can be credited to the new request. |
| [limits.go](internal/change/limits.go#L1) | 186 | `6ee21cddf0d5` | Explicit budget states support pause and stop. Logical deadline differs intentionally from the timer deadline by final-poll grace. Cancellation on restarting with zero remaining leaves state paused, so callers must also check context. |
| [observe.go](internal/change/observe.go#L1) | 259 | `8a44dd895a75` | Read-only observers join on cancellation. Node snapshots recover from repeated read failures. A failure reading any scaling group drops successes of other groups for that tick, limiting diagnostics. |
| [plan.go](internal/change/plan.go#L1) | 463 | `7d5260564123` | Fleet asks or proceeds when a single cluster can run. Aggregate exits separately retain read and busy failures. A cluster-level decision of NothingToDo may coexist with a nonzero failure exit. |
| [prepare.go](internal/change/prepare.go#L1) | 276 | `d2d3e7798db0` | Confirmation retries are bounded. The zero decision ends the run. **Finding confirmed** unplanned uses notAttempted without assigning the cluster status on context errors. Ordinary errors with prev keep the previous plan but omit cluster results. stopped also changes the overall status to Failed on timeout after stamping clusters Interrupted. |
| [question.go](internal/change/question.go#L1) | 179 | `5693c7e1074d` | New plans, changed plans and worsened gates have separate prompts. Fleet confirmation uses only cluster names and can be ambiguous for matching names in different regions. |
| [regate.go](internal/change/regate.go#L1) | 203 | `ac7bfcdae04d` | Worsening health prompts force a new read after human consent. Repeated findings are merged across steps. A recheck always applies phaseBusy even under skipped health. |
| [result.go](internal/change/result.go#L1) | 257 | `989225e31b4a` | Interrupt outranks verification issues. Independent partial failures differ from sequential failures. statusOf maps a set consisting of only skipped and unattempted rows to NothingToDo, including rows abandoned by a stop. |
| [roll.go](internal/change/roll.go#L1) | 224 | `5a9c9d5487e9` | Explicit names are deduplicated. Unread candidates cannot silently fall out of filters. Only collected, active targets with a pinned Kubernetes version can submit. Default selection relies on a de-duplicated snapshot. |
| [rollbackeligibility.go](internal/change/rollbackeligibility.go#L1) | 254 | `4827f920adf0` | Eligibility looks for newest matching updates and enforces a bounded rollback window. Equal timestamps for a successful rollback and upgrade favor the upgrade. Fresh checks reject different targets. |
| [rollbackplan.go](internal/change/rollbackplan.go#L1) | 188 | `414dee350def` | A rerun after a completed rollback derives work at the current version. **Risk** rollbackControlPlaneBlockers checks aggregate collection state but accepts a collected nodegroup with an unknown zero version if atLeast treats zero as below target. See version helper. |
| [rollbacksteps.go](internal/change/rollbacksteps.go#L1) | 121 | `5f65e17c85bb` | Add-on compatibility requires a listed, parsable version and forbids upgrades. Unknown nodegroup versions share the atLeast issue under review in rollbackplan. |
| [rolldecide.go](internal/change/rolldecide.go#L1) | 87 | `5ba44de815ce` | CUSTOM outranks in-flight and reroll. **Risk** Missing or unknown AMI types skip initial selection, but redecideRoll only rechecks CUSTOM and release drift. |
| [rollgate.go](internal/change/rollgate.go#L1) | 68 | `4af23ebec972` | Parallel offerings advice is joined by defer on every path. Batch quotas assess simultaneous work and sequential engine quotas assess one at a time. |
| [rollstart.go](internal/change/rollstart.go#L1) | 46 | `269dc57bd276` | Empty version refused and nonempty version sent explicitly. Release selection remains server-side, preserving the planned minor. |
| [rollverify.go](internal/change/rollverify.go#L1) | 192 | `cd93541da03a` | Unfollowed or failed rolls suppress batch verification. Nodegroup findings attach only to corresponding rows. Interrupt detection follows verification. Fresh fetch assumes a nonnil snapshot even on error. |
| [run.go](internal/change/run.go#L1) | 273 | `287dcc9bf42c` | Run validates consent before planning. Whole-run wait budgets become parents of later reads, while independent changes use a budget per wait. Event callbacks are serialized under the runner lock. |
| [scale.go](internal/change/scale.go#L1) | 356 | `1a243a46ba41` | Unknown sizes block changes. Direction-specific gates handle drain versus quota and preserve omitted fields. **Finding** scaleOutsideHint offers a direct command even for a scale down when another nodegroup is UPDATING, despite wording the advice as relief for a capacity shortage. No update-type check distinguishes a roll from another config change. |
| [scalerun.go](internal/change/scalerun.go#L1) | 157 | `4e8fa2aaae1b` | Fresh size changes cause skip or failure. **Risk** Bounds-only successes return before judging a terminal DELETING or failed resource. This matches the local table but differs from the postcondition for explicit desired size. |
| [step.go](internal/change/step.go#L1) | 206 | `3377794ec24e` | Delivery evidence separates proven non-delivery from attempted requests. **Risk** A transport error from a sent request concurrent with cancellation can remain a generic failure on StepInProgress. deliveryFailure does not force ReasonInterrupted when the parent is cancelled, so interrupt classification depends on the transport error. |
| [upgradecatchup.go](internal/change/upgradecatchup.go#L1) | 112 | `2c4920f9a6f4` | Pre-roll and unsettled-at-live subsets are disjoint. Unknown catalogues remain blockers. Empty catalogues are discarded when add-ons are in scope, leaving the next hop to decide compatibility. |
| [upgradehops.go](internal/change/upgradehops.go#L1) | 56 | `cfc71819b3f6` | Bounds the plan to 100 hops and counts steps to avoid a wrapping final loop for valid nonnegative minors. Unknown versions bypass beyondKubeletSkew. |
| [upgradeparts.go](internal/change/upgradeparts.go#L1) | 57 | `5ae27678619c` | An entirely empty explicit selection errors out. Duplicates preserve first-seen order. Mixed empty and known tokens keep the known parts. |
| [upgradeplan.go](internal/change/upgradeplan.go#L1) | 300 | `028b639b7b35` | Live catch-up precedes simulated future hops. The target offer read may fail without blocking work. Failed read still carries a failure to the result. Simulation leaves custom and explicitly skipped groups untouched. |
| [upgradereadiness.go](internal/change/upgradereadiness.go#L1) | 194 | `3ad5c2b543b8` | Real refresh requires evaluated insights for the exact hop. **Risk** Missing nodegroup versions count as within skew, and a mismatch of Kubernetes majors is also ignored by the predicate. |
| [upgraderequest.go](internal/change/upgraderequest.go#L1) | 207 | `53124e520ba0` | Reviewed requests include skip lists, skip-insights, rollback duration and flags affecting admission. Confirmation mode can change between plan and run by design. Timeout accepts whole minutes in [2h,168h] or zero. |
| [upgradescope.go](internal/change/upgradescope.go#L1) | 206 | `243b5b023a0f` | Missing control-plane scope rules out moving to a different version and missing add-ons limit the plan to one hop. Manual steps retain blockers for incompatible before-roll add-ons. Follow-up commands preserve explicit skip names. |
| [upgradesteps.go](internal/change/upgradesteps.go#L1) | 183 | `f2af32c3bb45` | **Finding** addonSteps skips a newer installed add-on even when the target catalogue does not contain it. At catch-up this can discard an incompatible live add-on from lag, skip the repair, then allow a control-plane move. Also, a cluster currently UPDATING makes every subsequent control-plane hop Attach, even hops no existing update can reach. |
| [version.go](internal/change/version.go#L1) | 123 | `4a0e2f6176f8` | atLeast rejects unknowns on either side, so the zero-version concern in rollbackplan is ruled out. addonDone accepts newer versions in upgrades without catalogue membership, corroborating the gap in upgradesteps. minorsLeft rejects other majors while versionDone compares by order. |
| [wait.go](internal/change/wait.go#L1) | 552 | `89a1bf9530e4` | Batched polls are reported in caller order. Unstarted polls remain open to be classified as cancelled. Deadline polls retain terminal outcomes, while not-found retries have a separate bound. Missing scale sizes fail reads. |
| [watch.go](internal/change/watch.go#L1) | 299 | `e86e11dc63fa` | Watched changes expose no steering. Nodegroup verification cancellation preserves the successful remote step while marking the watch interrupted. **Risk** watchKind accepts StepAddon but waitInFlight compares named versions with the Kubernetes parser. Add-on watches fall outside the public comment's stated scope. |

### internal/cmd/addon

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [addon.go](internal/cmd/addon/addon.go#L1) | 35 | `71eae1146ace` | Parent registers list, describe and update with help fallback. |
| [describe.go](internal/cmd/addon/describe.go#L1) | 152 | `e195e9619e87` | Single-row indexing relies on explicit-name fetch retaining failed rows. |
| [list.go](internal/cmd/addon/list.go#L1) | 125 | `6d34cc51d666` | List normalizes nil add-ons and passes failures to exit handling. |
| [update.go](internal/cmd/addon/update.go#L1) | 160 | `e32585af5030` | Explicit empty version reaches provider resolution and defaults to latest. |

### internal/cmd/changecmd

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [changecmd.go](internal/cmd/changecmd/changecmd.go#L1) | 251 | `e446e6945918` | Renderer closes before output and prompts pause drawing. |
| [exithelp.go](internal/cmd/changecmd/exithelp.go#L1) | 41 | `c95ab702d51e` | Shared exit explanations cover 0 to 4 with optional verification code 5. |
| [renderer.go](internal/cmd/changecmd/renderer.go#L1) | 243 | `48a56bf41391` | Poll history resets per plan and update. Fleet labels omit region. |
| [rollrenderer.go](internal/cmd/changecmd/rollrenderer.go#L1) | 191 | `a6529a85ae92` | Changing steps drains held lines and resets frame throttling. |

### internal/cmd/cluster

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [cluster.go](internal/cmd/cluster/cluster.go#L1) | 34 | `e2dfef758bdc` | Cluster parent registers all five operations. |
| [describe.go](internal/cmd/cluster/describe.go#L1) | 342 | `63971dba2efd` | Health and ready counts merge after both jobs finish on separate node slices. |
| [list.go](internal/cmd/cluster/list.go#L1) | 314 | `ce8b51c4f6af` | Filtered health work has a separate queue and explicit unread rows on cancellation. |
| [rollback.go](internal/cmd/cluster/rollback.go#L1) | 153 | `79e869c168a2` | Rollback duration is validated before provider construction. |
| [upgrade.go](internal/cmd/cluster/upgrade.go#L1) | 215 | `b187e444a2a6` | Explicit empty part and nodegroup selectors lose their scope. |
| [upgradecheck.go](internal/cmd/cluster/upgradecheck.go#L1) | 556 | `26f1e8432af1` | Filtered insights do not alter verdict. Failed add-on lookup can display none published. |

### internal/cmd/contextcmd

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [add.go](internal/cmd/contextcmd/add.go#L1) | 125 | `14c218ffa289` | Save precedes output. Add with --use lacks the override warning of use. |
| [context.go](internal/cmd/contextcmd/context.go#L1) | 104 | `59bac22b2663` | Explicit parent argument guard rejects unknown subcommands. |
| [current.go](internal/cmd/contextcmd/current.go#L1) | 53 | `556759e0a66b` | No active context leaves stdout empty. |
| [list.go](internal/cmd/contextcmd/list.go#L1) | 68 | `d1ee93528355` | Unknown override warns and still lists saved choices. |
| [remove.go](internal/cmd/contextcmd/remove.go#L1) | 66 | `db572f0a9867` | Removal publishes before acknowledgment. |
| [use.go](internal/cmd/contextcmd/use.go#L1) | 162 | `36b470e55744` | Numeric names can collide with menu indices and silently choose another context. |

### internal/cmd/fleetcmd

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [completion.go](internal/cmd/fleetcmd/completion.go#L1) | 107 | `b21cf4ae6425` | Completion applies global options and bounds AWS calls without kubeconfig guessing. |
| [fleetcmd.go](internal/cmd/fleetcmd/fleetcmd.go#L1) | 279 | `bfdf0239552d` | Mutations use explicit or home regions. Empty filters avoid broad sweeps. |
| [kube.go](internal/cmd/fleetcmd/kube.go#L1) | 66 | `b4d29e35755f` | Missing config and endpoint mismatch warn while other errors stop. |
| [progress.go](internal/cmd/fleetcmd/progress.go#L1) | 77 | `c1f27772bef0` | Progress serializes snapshots and clears status on redraw. |

### internal/cmd/gendocs

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [files.go](internal/cmd/gendocs/files.go#L1) | 51 | `0e19a0fbf2f1` | A later rename error can leave earlier pages installed despite the all-or-nothing comment. |
| [gendocs.go](internal/cmd/gendocs/gendocs.go#L1) | 156 | `27e77ecb6f6b` | Stale-page cleanup treats any matching filename as generated, including hand-written pages. |

### internal/cmd/nodegroup

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [describe.go](internal/cmd/nodegroup/describe.go#L1) | 267 | `cdf7a826ba6f` | Missing Kubernetes access warns and omits workload counts. |
| [list.go](internal/cmd/nodegroup/list.go#L1) | 203 | `8ba2933e951b` | AMI filter runs after enrichment and stable sort retains name tie-break. |
| [nodegroup.go](internal/cmd/nodegroup/nodegroup.go#L1) | 72 | `c276161cc19c` | Filter mapping uses all instance types and known AMI status. |
| [scale.go](internal/cmd/nodegroup/scale.go#L1) | 162 | `5d124d9461d9` | Changed flags preserve desired zero independently of omitted sizes. |
| [update.go](internal/cmd/nodegroup/update.go#L1) | 260 | `33ced0902062` | Fleet changes reject simultaneous cluster and kube-context flags. |

### internal/cmd/root

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [root.go](internal/cmd/root/root.go#L1) | 413 | `326ff9192903` | Region flags check explicit emptiness. Equivalent protection is missing on upgrade scope flags. |

### internal/cmd/status

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [status.go](internal/cmd/status/status.go#L1) | 501 | `de93ed2fb665` | Failure exit precedes fleet policy. Stale AMI ages can go negative on clock reversal. |

### internal/cmd/ui

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [stderr_unix.go](internal/cmd/ui/stderr_unix.go#L1) | 49 | `b83887302eef` | Descriptor restoration is one-shot. Saved duplicate lacks close-on-exec. |
| [stderr_windows.go](internal/cmd/ui/stderr_windows.go#L1) | 27 | `b7c744e19074` | Replacing global stderr differs from Unix descriptor handling. Windows needs runtime race coverage. |
| [ui.go](internal/cmd/ui/ui.go#L1) | 340 | `c332427de025` | Shutdown reports before cancellation and join. An unacknowledged submission can still be labeled did not start. |

### internal/cmd/version

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [version.go](internal/cmd/version/version.go#L1) | 122 | `b96d719c9bbf` | Advisory update runs only after successful output to a terminal. |

### internal/cmdutil

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [aws.go](internal/cmdutil/aws.go#L1) | 126 | `697742cd9971` | Active context snapshot and provider initialization have separate locks and retry failures. |
| [changeflags.go](internal/cmdutil/changeflags.go#L1) | 68 | `dc67909b2b1f` | Polling and wait limits differ on zero. Contradictory health flags rejected. |
| [confirm.go](internal/cmdutil/confirm.go#L1) | 44 | `dc9d16a0f9ba` | Prompt failure prevents authorization and only y or yes consents. |
| [context.go](internal/cmdutil/context.go#L1) | 37 | `336b0e9d879b` | Override lookup delegates to the pinned selection when configured. |
| [deadline.go](internal/cmdutil/deadline.go#L1) | 20 | `8a827a68b2f4` | Zero timeout retains parent cancellation. |
| [errors.go](internal/cmdutil/errors.go#L1) | 49 | `a240a02daa4e` | ExitError retains its explicit code through wrappers. |
| [factory.go](internal/cmdutil/factory.go#L1) | 99 | `a6e5eadb4748` | Dependencies separate observer ticks from polling timers and scope providers to one run. |
| [filter.go](internal/cmdutil/filter.go#L1) | 155 | `c5cd81b6e0a8` | Checked wildcard boundaries and compiled predicates. |
| [iostreams.go](internal/cmdutil/iostreams.go#L1) | 133 | `de89153438cd` | Checked stream-specific terminal and locale decisions. |
| [kube.go](internal/cmdutil/kube.go#L1) | 41 | `fdde34f73bca` | Successful connections cached by complete target under lock. |
| [output.go](internal/cmdutil/output.go#L1) | 82 | `bec54195449a` | Checked format validation and encoding errors. |
| [print.go](internal/cmdutil/print.go#L1) | 122 | `6a1b7f3b40e8` | Checked failure counts, cancellation and write precedence. |
| [prompt.go](internal/cmdutil/prompt.go#L1) | 72 | `2c1e9382a869` | Cancellation wins, blocked stdin read survives until input or exit. |
| [sort.go](internal/cmdutil/sort.go#L1) | 41 | `4d63b142fb07` | Checked canonical sort keys and defaults. |
| [target.go](internal/cmdutil/target.go#L1) | 292 | `270b3a3066f4` | Checked target precedence, empty inputs, read-only kube fallback and region binding. |
| [watch.go](internal/cmdutil/watch.go#L1) | 102 | `1b5a782c5d4f` | Checked buffered redraw, partial retries and Ctrl+C. |

### internal/contexts

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [contexts.go](internal/contexts/contexts.go#L1) | 222 | `1f4e07561080` | Checked strict YAML and previous pointer repair. Concurrent saves are last-writer-wins. |

### internal/domain

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [identity.go](internal/domain/identity.go#L1) | 30 | `b72088faa9e3` | Checked region and cluster key composition. |
| [version.go](internal/domain/version.go#L1) | 63 | `8e3e3f22dce8` | Numeric parsing accepts 0.0 as unknown. |

### internal/exitcode

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [exitcode.go](internal/exitcode/exitcode.go#L1) | 14 | `75e8f8d0418d` | Checked distinct exit outcomes. |

### internal/fanout

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [alongside.go](internal/fanout/alongside.go#L1) | 27 | `c495db91ebd3` | Wait joins observer after cancellation. |
| [foreach.go](internal/fanout/foreach.go#L1) | 61 | `52f4798fb6af` | Checked slot acquisition and ordered unstarted suffix. |
| [memo.go](internal/fanout/memo.go#L1) | 115 | `f60e9575952e` | Checked waiter cancellation, panic cleanup and failed entry eviction. |

### internal/fleet

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [addons.go](internal/fleet/addons.go#L1) | 232 | `3214b6b641a4` | Checked lookup task indices and partial describe failures. |
| [addonversion.go](internal/fleet/addonversion.go#L1) | 135 | `ea860ef59e0b` | FieldsFunc drops empty segments so 1..2 passes validation. |

### internal/fleet/aminotes

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [aminotes.go](internal/fleet/aminotes/aminotes.go#L1) | 285 | `0dc2ec0e41e5` | Checked HTTP bounds. Raw tags and highlights can contain terminal controls. |

### internal/fleet

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [discovery.go](internal/fleet/discovery.go#L1) | 56 | `20eafefca7d0` | Checked generation rotation and backward clock reset. |
| [document.go](internal/fleet/document.go#L1) | 188 | `937d66cd137a` | Checked absent versus empty field groups and incomplete rows. |
| [failure.go](internal/fleet/failure.go#L1) | 55 | `f37264b03a58` | Checked regional error classification and unsent reads. |
| [fetch.go](internal/fleet/fetch.go#L1) | 450 | `efc9a9a78e49` | Checked describe barrier, calendar join, advisory reads and repeated cursors. |
| [findings.go](internal/fleet/findings.go#L1) | 197 | `ba764c36f9f7` | Checked support precedence and failed resource counts. |

### internal/fleet/fleetdata

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [ami.go](internal/fleet/fleetdata/ami.go#L1) | 105 | `05cdd7ed6cdb` | Checked AMI variant selection and unknown type fallback. |
| [calendar.go](internal/fleet/fleetdata/calendar.go#L1) | 49 | `ddc67e02df21` | Checked contiguous fallback dates and premium constant. |
| [regions.go](internal/fleet/fleetdata/regions.go#L1) | 47 | `790fbebdb5b0` | Checked partition selection and defensive slice copy. |

### internal/fleet

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [kube.go](internal/fleet/kube.go#L1) | 214 | `52cd04783c2b` | Checked UID identity, pagination and error precedence. |
| [nodegroups.go](internal/fleet/nodegroups.go#L1) | 581 | `7fbceb68ece5` | Instance details use only the first scaling group. Absent groups become empty membership. |
| [reads.go](internal/fleet/reads.go#L1) | 46 | `cd30c1068944` | Checked requested field groups for each read preset. |
| [snapshot.go](internal/fleet/snapshot.go#L1) | 353 | `0a544cd169f3` | Checked add-on health and AMI status precedence. First-group instance scope is documented. |
| [support.go](internal/fleet/support.go#L1) | 164 | `6149d04230e6` | Missing live extended end can override a complete fallback window and yield Unsupported. |
| [sweep.go](internal/fleet/sweep.go#L1) | 150 | `5a8ed0bf073a` | Checked named versus default failures and cancellation placeholders. |
| [tickets.go](internal/fleet/tickets.go#L1) | 33 | `331fcbccb8df` | Checked regional ticket ownership and no-limit path. |
| [updates.go](internal/fleet/updates.go#L1) | 146 | `b4179cfeb278` | Checked update ID binding and rollback time bounds. Unstarted suffix returns nil error. |
| [version.go](internal/fleet/version.go#L1) | 15 | `33e4b2562f07` | Checked skew constant and version alias. |

### internal/health

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [addons.go](internal/health/addons.go#L1) | 85 | `a2268530fd48` | Checked unreadable precedence and repair warnings. |
| [availability.go](internal/health/availability.go#L1) | 138 | `8b06f63155a1` | Missing zones excluded from advisory comparison. |
| [capacity.go](internal/health/capacity.go#L1) | 179 | `c8fe4686f1c3` | Partial CPU coverage can pass. Checked peak escalation and chunk cancellation. |
| [checks.go](internal/health/checks.go#L1) | 19 | `d79d0724405e` | Checked preflight ordering and AWS-only filtering. |
| [controlplane.go](internal/health/controlplane.go#L1) | 259 | `3012321cb1e9` | MetricDataResult status is ignored, allowing failed individual queries to look absent. |
| [fleet.go](internal/health/fleet.go#L1) | 24 | `d084a0cd9a8f` | Checked support precedence over stale findings. |
| [gate.go](internal/health/gate.go#L1) | 285 | `cb2081d0bdf8` | Checked force, strict mode, unreadable exits and worsening findings. |
| [health.go](internal/health/health.go#L1) | 346 | `de5348f9f64c` | Checked check metadata, unreachable fallback and failure deduplication. |
| [nodes.go](internal/health/nodes.go#L1) | 177 | `16ad9378b2c4` | Checked target status and readiness threshold. Future timestamps qualify for join grace. |
| [pdbs.go](internal/health/pdbs.go#L1) | 607 | `c81580d063d7` | Unknown desired size counts as zero. Partial target matches narrow drain checks prematurely. Checked budget overlap, sync and worst-case loss. |
| [quotas.go](internal/health/quotas.go#L1) | 595 | `c98dee1f839e` | Checked quota fallback and parallel surge accounting. Missing type counts contribute zero to instance usage. |
| [readiness.go](internal/health/readiness.go#L1) | 213 | `ffd1c1c77bc5` | Skew can pass failed lists, unknown node versions and unavailable add-on comparisons. |
| [readinessreport.go](internal/health/readinessreport.go#L1) | 118 | `39f79d3c00f5` | Readiness folds checks without considering failed snapshot lists directly. |
| [reads.go](internal/health/reads.go#L1) | 207 | `22bed63e2ef4` | Checked shared list errors, connection classification and cancellation cause. |
| [utilization.go](internal/health/utilization.go#L1) | 84 | `127364de01d1` | Checked capacity-weighted ratios and missing metrics fallback. |
| [verify.go](internal/health/verify.go#L1) | 408 | `66cc0d4ee06f` | A disappearing unready replacement can yield Pass with zero new nodes. Checked pending baseline and deadlines. |
| [workloads.go](internal/health/workloads.go#L1) | 147 | `6a4820b4af3b` | Empty phase or missing container statuses can count as healthy. |

### internal/kube

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [client.go](internal/kube/client.go#L1) | 426 | `c9b76bd448f4` | In-cluster override checks name only across regions. Automatic URL match ignores scheme with explicit port and path. |
| [kubeconfig.go](internal/kube/kubeconfig.go#L1) | 167 | `36c94cd6ee20` | Checked ARN, eksctl and exec fallbacks. Fallback names lack length validation. |

### internal/noderoll

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [classify.go](internal/noderoll/classify.go#L1) | 108 | `14e9ed5de699` | Checked cordon precedence, UID fallback, pressure and version parsing. |
| [informers.go](internal/noderoll/informers.go#L1) | 223 | `1f8550b78593` | Checked sync timeout, watch health changes and factory shutdown. |
| [noderoll.go](internal/noderoll/noderoll.go#L1) | 90 | `e15a62858ac0` | Checked phase and warning snapshot contracts. |
| [observer.go](internal/noderoll/observer.go#L1) | 306 | `8b0b9b96411f` | Checked identity selection, cache proof, reclassification and close. |
| [pods.go](internal/noderoll/pods.go#L1) | 184 | `551c20346d83` | Checked UID invalidation, missed lists, termination and pod exclusions. |
| [tracker.go](internal/noderoll/tracker.go#L1) | 146 | `e6cba06ea7e9` | Checked replacement ordering, transitions and bounded history. |
| [warnings.go](internal/noderoll/warnings.go#L1) | 200 | `5c05ac689846` | Event deduplication omits namespace and can merge distinct pods. |

### internal/tui/backend

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [backend.go](internal/tui/backend/backend.go#L1) | 328 | `3de63ee42a52` | Checked work priority, queue overflow, immutable rows and shutdown admission. |
| [change.go](internal/tui/backend/change.go#L1) | 601 | `a83e6b7e8187` | Checked single consumption of proposals, claims, watch adoption, retention and shutdown. |
| [readiness.go](internal/tui/backend/readiness.go#L1) | 67 | `0f07381f8f2f` | Checked job identity before readiness publication. |
| [row.go](internal/tui/backend/row.go#L1) | 57 | `d35047c52a80` | Checked progress precedence against health and support. |
| [sweep.go](internal/tui/backend/sweep.go#L1) | 316 | `c8debe0f4416` | Checked replacement invalidation, failed-region baselines and row refresh. |

### internal/tui

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [change.go](internal/tui/change.go#L1) | 423 | `ed79ef07b396` | Old joining nodes can be counted twice in replacement denominator. Checked questions and phases. |
| [cluster.go](internal/tui/cluster.go#L1) | 206 | `0fbb450fc995` | Empty evaluated insight list shows every insight passing alongside the no-insights warning. |
| [dialog.go](internal/tui/dialog.go#L1) | 449 | `7248e70bc5cb` | Checked picker, cancellation, locked start and confirmation. Region omitted from title. |
| [draw.go](internal/tui/draw.go#L1) | 408 | `6eca4a09b039` | Negative heights panic in block allocation. Raw text reaches renderer. |
| [fleet.go](internal/tui/fleet.go#L1) | 465 | `806a37921ac3` | Unread add-ons counted under nodegroups while add-ons show current. Two stale reasons double-count one group. |
| [keys.go](internal/tui/keys.go#L1) | 374 | `fc68e9425bb1` | Checked modal dispatch, quit warning disarm and change controls. |
| [log.go](internal/tui/log.go#L1) | 145 | `ee07a0e64471` | Checked frozen copies, retention resets and merged ordering. |
| [model.go](internal/tui/model.go#L1) | 522 | `2f7ce85360d1` | Answer delay ages offscreen questions. Checked asynchronous start and focus ordering. |
| [resources.go](internal/tui/resources.go#L1) | 128 | `319c0d532f54` | Checked cache dimensions and column dropping. Failed lists can appear empty. |

### internal/tui/state

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [change.go](internal/tui/state/change.go#L1) | 139 | `8664201d006f` | Checked action identity and proposal ownership. Log retention contradicts append-only comment. |
| [state.go](internal/tui/state/state.go#L1) | 133 | `e0242bbe4da0` | Checked sweep and readiness completion markers and key identity. |

### internal/tui

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [view.go](internal/tui/view.go#L1) | 375 | `44238972bca2` | Change log strip filters on fleet selection rather than displayed change. Initial badge can say changes on before loading. |

### internal/updatecheck

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [updatecheck.go](internal/updatecheck/updatecheck.go#L1) | 247 | `8db5d03309d5` | Checked future cache dates, failed checks and release tag parsing. |

### internal/view

| Source | Lines | SHA-256 prefix | Review note |
|---|---:|---|---|
| [cells.go](internal/view/cells.go#L1) | 131 | `eca0882f2b6c` | Checked incomplete cells and optional readiness counts. |
| [change.go](internal/view/change.go#L1) | 489 | `318ad1d84a4d` | Multi-cluster plain section suffix omits region. Checked busy, manual and attached states. |
| [columns.go](internal/view/columns.go#L1) | 22 | `b4c43ca7461c` | Checked stable column identifiers. |
| [description.go](internal/view/description.go#L1) | 225 | `5f7d1e9bcabc` | Plain keys fold case and only deduplicate within individual sections. |
| [fleet.go](internal/view/fleet.go#L1) | 19 | `d47d9b465197` | Checked standing mapping and unknown fallback. |
| [health.go](internal/view/health.go#L1) | 77 | `2420df35035f` | Checked skipped checks and readiness status mapping. |
| [list.go](internal/view/list.go#L1) | 405 | `80655f82f7de` | Checked column floors, fallback, TSV whitespace handling and failure ordering. |
| [live.go](internal/view/live.go#L1) | 92 | `e18a666d4c92` | Checked frame replacement, partial writes and wrapped-row estimates. |
| [resources.go](internal/view/resources.go#L1) | 74 | `84440ca87435` | Checked AMI and add-on unknown status cells. |
| [role.go](internal/view/role.go#L1) | 161 | `b6c154c06746` | Checked role mapping, depth conversion and ASCII fallback. |
| [roll.go](internal/view/roll.go#L1) | 259 | `e47c200c6822` | An empty node list can show all desired nodes replaced and zero ready. |
| [theme.go](internal/view/theme.go#L1) | 173 | `61c2a439cf37` | Checked color and unknown AWS status fallbacks. |
| [width.go](internal/view/width.go#L1) | 63 | `3496f53f2ddd` | Checked truncation, alignment and CSI width accounting. |

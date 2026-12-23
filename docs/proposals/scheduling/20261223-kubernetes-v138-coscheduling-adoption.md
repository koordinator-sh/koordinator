---
title: Adopting Kubernetes v1.38 Workload-Aware Scheduling in Koordinator
authors:
  - "@TBD"
reviewers:
  - "@TBD"
creation-date: 2026-12-23
last-updated: 2026-12-23
status: provisional
see-also:
  - "/docs/proposals/scheduling/20261222-coscheduling-evolution-roadmap.md"
---

# Adopting Kubernetes v1.38 Workload-Aware Scheduling in Koordinator

This proposal evaluates the direct-adoption alternative to the staged
[Coscheduling Evolution Roadmap](20261222-coscheduling-evolution-roadmap.md). It starts with
what upstream actually schedules, then identifies what Koordinator can reuse and what it
must verify or build before cutover. It does not change the roadmap's sequencing decision.

## What Kubernetes v1.38 schedules

The examples below describe the tagged [Kubernetes v1.38.0](https://github.com/kubernetes/kubernetes/releases/tag/v1.38.0)
implementation with the relevant feature gates and the default scheduler plugins for those
gates. They illustrate source behavior, not cluster test results.

### Use case 1: Start a flat gang of four workers

The producer creates a standalone `PodGroup`; no `Workload` object is required. These are
excerpts from the group and from **each** worker's Pod spec in the same namespace:

```yaml
apiVersion: scheduling.k8s.io/v1beta1
kind: PodGroup
metadata:
  name: workers-0
spec:
  schedulingPolicy:
    gang:
      minCount: 4
---
# In each worker Pod:
spec:
  schedulingGroup:
    podGroupName: workers-0
```

| Situation at initial scheduling | What v1.38 does |
| --- | --- |
| Only three member Pods are visible to the scheduler. | The queue readiness check holds the group. No resource-fit attempt is needed to tell that the minimum cannot be met. |
| All four Pods are visible, but an attempt can place only three. | The group can enter the scheduling cycle, but the placement fails quorum. The trial assignments do not proceed to Bind. Group preemption may try to make room; otherwise the group can retry. |
| The attempt finds placements for all four, but one Pod later fails live Reserve or binding. | The placement passed quorum. The other three can still bind; the scheduler does not undo their successful binds. A later attempt can count already scheduled members toward the minimum. |

`minCount` is a placement threshold, not a replica count, a guarantee that four Pods bind,
or a check that four Pods are Ready. Queue readiness, snapshot placement, and live binding
are three separate checks.

### Use case 2: Place Prefill and Decode instances within one spine

A controller creates a `Workload` containing group templates, then instantiates the runtime
objects below. The scheduler consumes those runtime objects, not the templates themselves.
Each arrow represents a child's `spec.parentCompositePodGroupName`; each Pod references
only its instance leaf.

```text
root (CompositePodGroup, minGroupCount=2, topology key=spine)
├── prefill (CompositePodGroup, minGroupCount=1)
│   └── prefill-0 (PodGroup, minCount=4, topology key=block)
└── decode (CompositePodGroup, minGroupCount=2)
    ├── decode-0 (PodGroup, minCount=2, topology key=block)
    └── decode-1 (PodGroup, minCount=2, topology key=block)
```

- **Child-group quorum.** Assume all eight Pods are visible and none has been placed. If
  `decode-1` cannot place both its members in any considered placement, `decode` cannot
  supply the root with its second successful child. `prefill` may fit on its own but does
  not proceed to Bind from that failed root attempt. A flat `minCount: 8` could instead
  accept eight Pods with the wrong role mix if surplus Pods were present.
- **Nested topology.** The root selects a candidate `spine` label value. Each leaf considers
  only nodes within that candidate and uses one `block` label value. Leaves need not use
  distinct blocks. The labels must represent the physical domains; Kubernetes does not infer
  their relationships from a topology graph.
- **Replacement.** If one `decode-1` member is lost but another remains bound, a subsequent
  placement attempt uses the surviving Pods to pin applicable `spine` and `block` domains.
  The generator does not move survivors to fix a missing or conflicting domain.

### Code path: From group readiness to binding and retry

1. **Queue the root.** [`addPodToSchedulingQueue`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/eventhandlers.go#L254-L277)
   records Pod membership before adding it to the queue. The queue's
   [`addPodGroupMember`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/backend/queue/scheduling_queue.go#L1039-L1128)
   uses one entity for the standalone leaf or composite root, not one entry per worker or
   per leaf in the tree. [`GangScheduling.PreEnqueue`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/framework/plugins/gangscheduling/gangscheduling.go#L200-L227)
   resolves root readiness and holds a group with missing ancestors or too few members
   (ready child groups for a composite).
2. **Pop and validate one group attempt.** [`ScheduleOne`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one.go#L68-L90)
   calls `NextEntity` and dispatches the group to
   [`scheduleOnePodGroup`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one_podgroup.go#L44-L128),
   which refreshes the snapshot, reconciles and validates the hierarchy, then calls `podGroupCycle`.
3. **Test and score placements on the snapshot.** `podGroupCycle` calls
   [`RunRootSchedulingAlgorithm`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/algorithm_podgroup.go#L184-L294).
   The framework exposes [`PlacementGenerate`, `PlacementFeasible` and `PlacementScore`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/staging/src/k8s.io/kube-scheduler/framework/interface.go#L814-L905).
   [`TopologyPlacement.GeneratePlacements`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/framework/plugins/topologyaware/topology_placement.go#L53-L148)
   narrows the parent candidate and accounts for scheduled members. At a leaf, the scheduler
   runs the per-Pod fit and scoring path (`PreFilter`/`Filter`/`Score`), then uses
   [`AssumeAndReserveInSnapshot`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/algorithm_podgroup.go#L349-L391)
   to make earlier placements visible to later members. Those trial changes are rolled back.
   [`GangScheduling.PlacementFeasible`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/framework/plugins/gangscheduling/gangscheduling.go#L229-L250)
   passes when `Scheduled >= minCount`, fails when `Scheduled + Remaining < minCount`, and
   otherwise returns `Wait` to keep evaluating the current placement. The
   [composite algorithm](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/algorithm_podgroup.go#L997-L1107)
   recurses over children and counts successful child groups toward `minGroupCount`. A
   [failed ancestor](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one_podgroup.go#L396-L466)
   prevents a successful child from advancing to live binding.
4. **Submit successful assignments per Pod; try preemption on eligible failures.**
   [`submitPodGroupResult`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one_podgroup.go#L593-L674)
   loops through the successful assignments. For each Pod,
   [`prepareForBindingCycle`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one.go#L228-L267)
   performs live-cache Assume, Reserve and Permit and, on successful preparation, the caller
   immediately launches that Pod's binding goroutine. The
   [binding cycle](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one.go#L386-L437)
   runs `WaitOnPermit`, PreBind and Bind. Another member can still be in preparation. The
   native gang plugin's placement `Wait` is not Permit, and the native cycle has neither
   a group-wide pre-Bind barrier nor transactional Bind.
   An exact `Unschedulable` root result can instead invoke
   [`PodGroupPostFilter`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one_podgroup.go#L328-L364).
   The [group preemption evaluator](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/framework/preemption/podgrouppreemption.go#L175-L194)
   reruns placement with candidate victims removed from the snapshot; `DefaultPreemption`
   can actuate preemption and return per-Pod nominations for a later attempt, not binds.
5. **Requeue remaining work.** [`AddAttemptedPodGroupIfNeeded`](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/backend/queue/scheduling_queue.go#L1342-L1465)
   regroups unsuccessful members and arrivals during the attempt. Failed groups use ordinary
   retry/backoff handling, not a dedicated minimum retry interval; an enabled
   `SchedulerPopFromBackoffQ` can pop from backoff when the active queue is empty. The
   [`*InitiallyScheduled` conditions](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one_podgroup.go#L699-L754)
   remain true after the first successful placement. They do not attest to Bind or Pod
   readiness and do not bypass placement quorum on subsequent attempts.

### API and enablement boundaries

| Native object | Released contract |
| --- | --- |
| `PodGroup` | Namespaced runtime leaf. `schedulingPolicy` is `basic` (no gang quorum) or `gang` with a positive, mutable `minCount`. A standalone leaf does not need a `Workload`. |
| `Pod` | `spec.schedulingGroup.podGroupName` is an immutable, same-namespace name reference set at creation, not a legacy membership label. Use a fresh runtime group name for each workload incarnation. |
| `Workload` | Controller-facing template. A composite and its descendants reference templates in the same `Workload` through `spec.workloadRef`. Template keys cannot be added or removed after creation; dynamic instance creation is a producer design question, not implied by the initial template mapping. |
| `CompositePodGroup` | Namespaced runtime parent. A gang parent counts successful child groups via `minGroupCount`; its children must also use gang policy. A hierarchy is limited to depth five and requires consistent workload, scheduler name, priority and preemption policy. Each constrained group supports one hard topology label key. |

Enable `GenericWorkload` on the API server and scheduler and serve the beta API on the API
server (`--runtime-config=scheduling.k8s.io/v1beta1=true`). Enable
`TopologyAwareWorkloadScheduling` for topology and also `CompositePodGroup` for nested groups.
These beta gates are default-off in this release. The [default scheduler profile](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/apis/config/v1/default_plugins.go#L68-L93)
adds `GangScheduling` with `GenericWorkload` and the topology placement plugins with
`TopologyAwareWorkloadScheduling`. A custom producer does not need `WorkloadWithJob`;
the built-in Job controller integration has its own gate. See the tagged
[API types](https://github.com/kubernetes/kubernetes/blob/v1.38.0/staging/src/k8s.io/api/scheduling/v1beta1/types.go)
and [runtime hierarchy validation](https://github.com/kubernetes/kubernetes/blob/v1.38.0/pkg/scheduler/schedule_one_podgroup.go#L177-L305).

## Scope of direct adoption

*Direct adoption* uses the upstream `Workload`, `CompositePodGroup` and `PodGroup` APIs
and lets the upstream scheduler own queueing, placement and binding for native workloads.
The target is a **full Koordinator rebase to v1.38** and a working proof on one scheduler
profile from that baseline: an upstream two-level workload schedules successfully while the
Koordinator plugins required by that workload remain effective. This covers the native cases in
[#3289](https://github.com/koordinator-sh/koordinator/issues/3289)–[#3292](https://github.com/koordinator-sh/koordinator/issues/3292).
It accepts native placement quorum and per-Pod binding, including partial binding after a
successful placement. It does not add a second membership CRD or a group pre-Bind barrier.
Manifests are enough for the proof; controller automation and production release are not
required. Existing legacy workloads, producer templates and status consumers are unchanged.

## Legacy compatibility and migration eligibility

These checks inform future migration, not the proof. No legacy input translator, template
conversion or status adapter is required. The proof validates only the Koordinator policies
and plugins used by the selected native workload.

| Capability | Eligibility check for a later migration |
| --- | --- |
| Input discovery | Legacy Pods use a `scheduling.sigs.k8s.io` PodGroup label, a deprecated label, or the gang annotations. Migrate producers, not just group objects. Reproduce the legacy input precedence in the translator and report conflicts instead of silently changing membership. `minResources` is not consumed by Koordinator Coscheduling, and `total-number` is not the admission threshold; do not invent native scheduling constraints for them. Keep old status and metadata available during migration if existing clients require them. |
| Admission and recovery | Map `minMember` or `min-available` to native `gang.minCount` for a flat placement quorum without a Koordinator wrapper. Native `gang` is closest to `waiting-and-running` because it counts members already scheduled or assumed in the snapshot. It has no field for `only-waiting` or the post-success bypass of `once-satisfied`; `basic` removes the quorum rather than reproducing `NonStrict` waiter behavior. Compare startup, failed placement, extra members, replacement and scale-out. Workloads that require non-equivalent modes stay on the legacy path. |
| Permit timeout | Neither native policy exposes `spec.scheduleTimeoutSeconds` or `waiting-time`. Workloads that depend on the old group Permit timeout stay on the legacy path. Placement `Wait` and queue backoff are not timeout equivalents. |
| Multi-gang admission | Legacy `/groups` requires every referenced gang's own floor. A native gang composite with one leaf per legacy gang and `minGroupCount` equal to the number of leaves can express this **placement** quorum for a compatible same-namespace tree. It does not reproduce cross-namespace membership, arbitrary references between existing groups or the legacy Permit barrier. Flattening the quotas to a sum loses the per-gang minima. |
| Network topology (opt-in) | Native `spec.schedulingConstraints.topology: [{key: <node-label-key>}]` can express one hard domain per tree node, including startup `MustGather` where the node labels represent the same domains. Map `ClusterNetworkTopology` to suitable labels or adapt placement generation. Per-layer Pod-count multiples, `/network-topology-index` ordering and selector-based locality scoring have no direct field mapping; use policy hooks where supported. |
| Reservation and group preemption | Reuse native group preemption simulation and per-Pod nominations if equivalent; `disruptionMode: {all: {}}` controls victim grouping, not gang admission. Validate device and Reservation plugins for both trial and live `Reserve`/`Unreserve`, synthetic reservation members, consume-on-bind metadata, and Koordinator victim/nomination policy. Wire remaining policy into the native cycle, not a second preemption or binding loop. |
| Status and diagnosis | Native `PodGroupInitiallyScheduled` and `CompositePodGroupInitiallyScheduled` record initial placement and stay true after first success; they do not represent all successful binds, current readiness, or legacy phase/counts. Retain the legacy read view or per-Pod failure fan-out where consumers need it, and verify admission failures, placement failures and status-write volume separately. |

## Two-level workloads on the native cycle

Use manifests for the [Prefill/Decode hierarchy](#use-case-2-place-prefill-and-decode-instances-within-one-spine),
with node labels that already express the required spine and block domains. Verify one
integrated workflow rather than re-testing the upstream queue implementation:

- **Role and instance membership (#3289).** An incomplete required instance prevents the
  root placement. Add the missing member and verify that the intended role and instance
  quorums are met and the Pods bind.
- **Nested topology and replacement (#3290, #3291).** Verify one spine for the group and
  one block per instance. Recreate a member with the same leaf reference and verify that it
  stays in the surviving member's domain.
- **Heterogeneous members (#3292).** Use different resource requests or device constraints
  in the fixture and verify that each member lands on a node that meets its requirements.
  Record any missed feasible placement as a gap, not a commitment to a new planner.

Native per-Pod binding is accepted. A custom pre-Bind barrier and automatic group creation
or reconciliation by a workload controller are not prerequisites.

## Implementation and validation

**Acceptance.** The same v1.38-based `koord-scheduler` profile must pass the two-level
fixture above with the required Koordinator plugins enabled. A run on stock kube-scheduler
can serve as a reference, not as proof of Koordinator compatibility. Use native group
queueing and placement for the fixture; do not also enable Koordinator's legacy
Coscheduling for those Pods. In that profile, verify the relevant functions:

| Function | Evidence required when used by the fixture |
| --- | --- |
| `DeviceShare` | Differently constrained GPU members get devices that meet their requests. Abandoned trial assignments do not leak device allocations. |
| `Reservation` | An eligible member consumes the intended Reservation. Unsuccessful assignments release any capacity they held. |
| Other profile policies | Add a targeted check for each policy the workload actually needs, such as `NodeNUMAResource`, `ElasticQuota` or preemption. Do not infer compatibility from a successful Bind with those policies disabled. |

**Rebase and proof effort.** One person-week is five working days of engineering effort.
The [Koordinator baseline](../../../go.mod) pins Kubernetes v1.35.6. Rebase all Koordinator
components to v1.38 and qualify their builds and focused tests; then verify the native workload
on the rebased scheduler. These are planning estimates pending the initial build check.
Beyond dependency updates, the scheduler must use v1.38 `NextEntity` group dispatch for
native workloads, and the required plugins must work in both trial and live placement.

| Work package | Person-weeks | Exit criterion |
| --- | ---: | --- |
| Dependencies and toolchain | 0.5–1 | Align Kubernetes and its staging modules at v1.38.0-compatible versions, the Go toolchain and scheduler build dependencies. |
| Scheduler startup and native dispatch | 1–1.5 | Build and start `koord-scheduler` with the native group features; route native Pods through upstream group dispatch instead of the legacy `NextPod` wrapper. No port of the legacy Coscheduling path is required for this profile. |
| Required plugin adaptation and smoke checks | 1.5–2.5 | Port ordinary framework and configuration changes for the selected policies, initially `DeviceShare` and `Reservation`. Verify that they load and work through the group's trial and live Reserve/Unreserve paths. |
| **Scheduler rebase subtotal** | **3–5** | A runnable v1.38 scheduler profile with the required plugins. The initial build and integration check is capped at **1 person-week** and counted in this subtotal. |
| Other Koordinator components | 2–3 | Adapt `koord-manager`, `koordlet`, descheduler, runtime proxy and device daemon to the same baseline; build them and run focused tests. |
| **Full Koordinator rebase subtotal** | **5–8** | Includes the scheduler and all other component builds and focused tests. |
| Integrated workload validation | 1–2 | Prepare and run the two-level fixture with the selected plugins, test replacement and record results. |
| **Total for full rebase and working proof** | **6–10** | Full rebase plus integrated validation, assuming the test cluster, devices and required APIs are ready and no new framework hook is needed. |

The rebase estimate covers ordinary API and build changes, not production qualification.
If a required plugin needs a structural change rather than an API or configuration port,
record the blocker during the initial check and estimate that change separately.

A separate legacy-routing check is only needed if the test shares a cluster with another
scheduler. Controller automation, legacy migration, a pre-Bind barrier, planner changes,
a new retry policy and production release qualification are outside this proof. See the
[roadmap comparison](20261222-coscheduling-evolution-roadmap.md#effort-and-calendar-comparison)
for how this milestone differs from staged delivery.

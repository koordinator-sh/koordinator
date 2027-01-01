---
title: Coscheduling Evolution Roadmap
authors:
  - "@TBD"
reviewers:
  - "@TBD"
creation-date: 2026-12-22
last-updated: 2026-12-22
status: provisional
see-also:
  - "/docs/proposals/scheduling/20220901-gang-scheduling.md"
  - "/docs/proposals/scheduling/20250611-networktopology-aware-scheduling.md"
  - "/docs/proposals/scheduling/20260708-findonenode-inline-batch-scheduling.md"
---

# Coscheduling Evolution Roadmap

## Table of Contents

<!--ts-->

* [Coscheduling Evolution Roadmap](#coscheduling-evolution-roadmap)
    * [Summary](#summary)
    * [Motivation](#motivation)
        * [Where gang scheduling stands today](#where-gang-scheduling-stands-today)
        * [Structural weaknesses in the current implementation](#structural-weaknesses-in-the-current-implementation)
        * [New requirements: two-level gangs for disaggregated inference](#new-requirements-two-level-gangs-for-disaggregated-inference)
        * [Upstream Kubernetes: Workload-Aware Scheduling](#upstream-kubernetes-workload-aware-scheduling)
    * [Goals](#goals)
    * [Non-Goals](#non-goals)
    * [Overall strategy](#overall-strategy)
    * [Track 1 — Gang retry control](#track-1--gang-retry-control)
    * [Track 2 — Two-level gang model and atomic whole-group placement](#track-2--two-level-gang-model-and-atomic-whole-group-placement)
    * [Track 3 — Coexistence with upstream Kubernetes](#track-3--coexistence-with-upstream-kubernetes)
    * [Delivery plan and work breakdown](#delivery-plan-and-work-breakdown)
        * [Effort and calendar comparison](#effort-and-calendar-comparison)
    * [Testing plan](#testing-plan)
    * [Success criteria](#success-criteria)
    * [Risks and mitigations](#risks-and-mitigations)
    * [Alternatives considered](#alternatives-considered)
        * [Direct adoption of Kubernetes v1.38](#direct-adoption-of-kubernetes-v138)
    * [References](#references)
<!--te-->

## Summary

Coscheduling is one of the most-used Koordinator capabilities, and also the one whose core has
accumulated the most history: the gang model itself dates from 2022 and was designed for
homogeneous batch jobs; the current queue interaction (direct sibling injection via `NextPod()`)
and network-topology planning were layered on in 2025. Since then two things changed:

1. **The workloads changed.** Disaggregated LLM inference introduced roles with different
   shapes (Prefill/Decode), multi-Pod replicas, and per-role network locality requirements. The
   community has started to ask for these semantics explicitly
   ([#3289](https://github.com/koordinator-sh/koordinator/issues/3289),
   [#3290](https://github.com/koordinator-sh/koordinator/issues/3290),
   [#3291](https://github.com/koordinator-sh/koordinator/issues/3291),
   [#3292](https://github.com/koordinator-sh/koordinator/issues/3292)).
2. **The upstream changed.** Kubernetes is building Workload-Aware Scheduling
   ([KEP-4671](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/4671-gang-scheduling))
   which turns PodGroups into first-class scheduling-queue entities. It reached Beta in v1.37
   and remains Beta in v1.38. Some of Koordinator's private mechanisms will be subsumed; some
   will not.

This document proposes a three-track program that lets Koordinator move forward on both fronts
without betting exclusively on either:

- **Track 1 — Correctness and stability.** Give gangs a cause-aware, gang-level retry floor
  and stable, fan-out diagnostics — containing the failure modes of the sibling-injection path
  (retry storms, condition churn) without restructuring the dequeue path. This track is
  independent of new features and of the upstream timeline.
- **Track 2 — Two-level gang model.** Introduce role/instance semantics in the API, generalize
  the whole-group planner (`FindOneNode`) beyond homogeneous network-topology workloads, and
  make placement atomic per group before binding. This track also restructures the dequeue
  mechanism itself: a gang attempt is initiated only by a trigger Pod popped from the standard
  scheduling queue, replacing the `NextPod` sibling injection and restoring standard queue
  accounting by construction. This track is the substrate that the four community issues hang
  on.
- **Track 3 — Kubernetes convergence.** Define exactly what Koordinator adopts from
  Workload-Aware Scheduling (via baseline upgrades, not backports), what remains
  Koordinator-specific, and what Koordinator contributes back upstream.

The tracks are sequenced but not serialized: Track 1 lands first because it de-risks everything
else, Track 2 delivers user-visible capability, and Track 3 is triggered by upstream maturity
milestones rather than by Koordinator's own schedule.

## Motivation

### Where gang scheduling stands today

The [original gang design](20220901-gang-scheduling.md) (2022) established:

- A `PodGroup` CRD (`scheduling.sigs.k8s.io/v1alpha1`) plus annotation-based fallbacks,
  `strict`/`non-strict` modes, `minMember`, and the `GangGroup` construct for multi-group jobs.
- The coscheduling plugin: `Permit`-based release and a per-group `GangSchedulingContext`.
  Originally, sibling Pods were admitted by activating them into the standard scheduling
  queue (`ActivateSiblings`); since [#2417](https://github.com/koordinator-sh/koordinator/pull/2417)
  (May 2025), a `NextPod()` hook instead hands sibling Pods to the framework directly,
  bypassing the standard queue pop and introducing the `alreadyAttemptedPods` bookkeeping.

The capability has since been extended, in order:

- 2024-04, [#1996](https://github.com/koordinator-sh/koordinator/pull/1996): fairness and
  deadlock-free rework of the gang scheduling cycle.
- 2025-05, [#2417](https://github.com/koordinator-sh/koordinator/pull/2417): the
  `NextPodPlugin` direct sibling injection described above.
- 2025-10, [#2638](https://github.com/koordinator-sh/koordinator/pull/2638): network-topology
  aware coscheduling.
- 2026-07, [#3130](https://github.com/koordinator-sh/koordinator/pull/3130): the
  `FindOneNode` extension point returning a whole-job plan, and the inline batch scheduler.
- 2026-09, [#3220](https://github.com/koordinator-sh/koordinator/pull/3220): explicit
  `ActivateGang` wake-ups.

The network-topology workflow and the inline batch infrastructure are feature-gated and
currently scoped to the network-topology path.

### Structural weaknesses in the current implementation

These weaknesses are architectural consequences of the layered evolution above — some date
to the 2022 pod-count model, some to the 2024 move of quorum gating into `PreEnqueue`, some
to the 2025 sibling-injection mechanism — and all are observable in public issues today:

1. **Queue-accounting bypass.** `NextPod()` removes a sibling from the scheduling queue and
   rebuilds a `QueuedPodInfo` directly, so the sibling never enters the queue's in-flight
   bookkeeping. When such a Pod fails scheduling and QueueingHints
   ([KEP-4247](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/4247-queueinghint)) cannot find it
   in-flight, the failure falls back to `queueAfterBackoff`. Combined with
   `SchedulerPopFromBackoffQ`
   ([KEP-5142](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5142-pop-backoffq-when-activeq-empty), Beta and on by default
   since v1.33), a long-unschedulable gang can be retried as fast as the scheduling loop can
   turn around. The symptom class has been reported repeatedly since 2023
   ([#1701](https://github.com/koordinator-sh/koordinator/issues/1701),
   [#2559](https://github.com/koordinator-sh/koordinator/issues/2559),
   [#2856](https://github.com/koordinator-sh/koordinator/issues/2856)).
2. **Plugin-private admission bookkeeping.** While a gang cycle is in flight, `PreEnqueue`
   rejects members that are absent from the plugin's `alreadyAttemptedPods` set. The known
   wake-up race has been closed:
   [#3220](https://github.com/koordinator-sh/koordinator/pull/3220) made `ActivateGang`
   resolve the activation target under the gang lock with in-flight guards. The gate itself
   remains, however: correctness still depends on every
   wake-up path routing through plugin logic, so any future path that bypasses
   `ActivateGang` reintroduces stranded members. Track 2 removes the property by making the
   standard-queue trigger the only gang initiator.
3. **Unstable and incomplete failure reporting.** Gang failure messages name whichever member
   happened to fail first in that round. When the first-failed member alternates between
   rounds — which is what retry loops produce — the externally visible condition churns even
   though the underlying reason is constant, defeating per-Pod condition deduplication.
   [#3087](https://github.com/koordinator-sh/koordinator/pull/3087) optimized the failure
   patch path with a parallel, once-per-cycle fan-out to unattempted pending members, but the
   fanned-out message is still derived from the current round's fit error. Admission-stage
   rejections (members still waiting for quorum) are a separate, older gap: quorum gating has
   lived at `PreEnqueue` since
   [#2155](https://github.com/koordinator-sh/koordinator/pull/2155) (2024), and upstream
   Kubernetes does not surface queue-internal rejections in Pod status at all — the pods sit
   silently `Pending` ([#2884](https://github.com/koordinator-sh/koordinator/issues/2884), which proposes
   adopting [KEP-5501](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/5501-reflect-preenqueue-rejections-in-pod-status/README.md)).
4. **Per-role Pod-count admission only.** The admission gate (`basicGangRequirementsCheck` at
   `PreEnqueue`/`BeforePreFilter`) ANDs per-gang `minMember` count floors across the
   `GangGroup` — each role is a separate PodGroup, and each role only needs *some* Pods, not
   complete instances. There is no instance quantization and no cross-role instance pairing,
   so a group can be admitted with zero usable (complete) instances
   [#3289](https://github.com/koordinator-sh/koordinator/issues/3289).
5. **Homogeneous placement assumptions.** The network-topology solver derives candidate nodes
   and capacity from the triggering Pod, picks a single `MustGather` layer for the whole group,
   and distributes slots without re-checking per-Pod eligibility
   ([#3290](https://github.com/koordinator-sh/koordinator/issues/3290),
   [#3292](https://github.com/koordinator-sh/koordinator/issues/3292)).
6. **Topology is a startup-time concern only.** Once the group is satisfied, topology rules are
   forgotten; failover and scale-out place new Pods with no reference to the surviving
   members' domain
   ([#3291](https://github.com/koordinator-sh/koordinator/issues/3291)).
7. **Concurrency hygiene.** The `HasGangInit`/`WaitTime` reads reported in
   [#2966](https://github.com/koordinator-sh/koordinator/issues/2966) are fixed
   ([#3299](https://github.com/koordinator-sh/koordinator/pull/3299)), but the class is not
   closed: `GangGroupId`, `GangGroup` and `NetworkTopologySpec` are still read without the
   lock on scheduling and event paths, and `tryInitByPodGroup` rewrites them on every
   PodGroup update.

### New requirements: two-level gangs for disaggregated inference

The four issues filed on the same day share one root cause: today's gang model has only one
level — per-role Pod counts, with each role expressed as a separate PodGroup joined by
`GangGroup` annotations — while disaggregated inference needs two levels: roles, and
instances (replicas) within roles:

| Issue | Requirement in one line |
| --- | --- |
| [#3289](https://github.com/koordinator-sh/koordinator/issues/3289) | Admit groups by *complete role instances* (`minSubGroups` × `subGroupSize`), not by raw Pod count |
| [#3290](https://github.com/koordinator-sh/koordinator/issues/3290) | Express network topology constraints at **group scope** (all roles share a spine) and **instance scope** (each replica stays in one block) simultaneously |
| [#3291](https://github.com/koordinator-sh/koordinator/issues/3291) | Keep enforcing topology constraints during failover and scale-out, anchored to surviving members' domains |
| [#3292](https://github.com/koordinator-sh/koordinator/issues/3292) | Plan heterogeneous Pods (different GPU models/counts, CPU-only roles) in one group plan with per-Pod eligibility and resource accounting |

These requirements call for a joint placement decision. Staged Track 2 also requires a
stronger pre-Bind barrier, building on `FindOneNode` + inline batch scheduling
([20260708](20260708-findonenode-inline-batch-scheduling.md)), which covers the homogeneous,
topology-annotated case. The direct v1.38 alternative accepts native placement quorum and
per-Pod binding instead.

### Upstream Kubernetes: Workload-Aware Scheduling

[KEP-4671 "Gang Scheduling using Workload Object"](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/4671-gang-scheduling)
introduces Workload/PodGroup APIs and a Workload Scheduling Cycle in kube-scheduler:

| Kubernetes | State of Workload-Aware Scheduling | Relevance to Koordinator |
| --- | --- | --- |
| v1.35 | Alpha API; `PreEnqueue`/`Permit` barriers | Not adoptable in practice |
| v1.36 | Transitional workload scheduling cycle; [KEP-5832](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5832-decouple-podgroup-api) decouples the PodGroup API from the Workload API | Conceptual reference only; backporting would require private queue APIs |
| v1.37 | Beta (gate `GenericWorkload`, default off); PodGroup becomes a first-class queue entity: one pop per group, in-flight per group, group-level requeue | The long-term replacement for Koordinator's `NextPod` injection |
| v1.38 | Still Beta; extension points and composite/workload-aware capabilities continue to grow ([v1.38 blog](https://kubernetes.io/blog/2026/kubernetes-v1-38-workload-aware-scheduling/)) | Track maturity; GA expected in a later release |

The upstream group entity and scheduling cycle are candidates to replace private sibling
injection and provide native in-flight accounting. API compatibility and placement parity
are separate questions: see the [v1.38 adoption proposal](20261223-kubernetes-v138-coscheduling-adoption.md)
for the API mapping and the work needed to preserve Koordinator behavior.

## Goals

- Make gang retry behavior deliberate and observable: bounded, cause-aware, never
  event-amplified.
- Remove the private dequeue path so that gang members live by the same queue lifecycle as
  every other Pod.
- Deliver the two-level gang model requested by #3289–#3292 as a coherent API and planner,
  rather than four point fixes.
- Define the upstream convergence contract explicitly: what we adopt, when, what stays ours,
  and what we propose upstream.
- Structure the work so that many contributors can pick up well-bounded pieces.

## Non-Goals

- Multi-scheduler distributed atomicity. Coordination across independent scheduler processes
  remains out of scope; Koordinator's existing mechanisms (e.g. Reservation) apply unchanged.
- Transactional all-members API Bind. Binding stays per-Pod on both routes; staged Track 2
  adds a barrier before binding, not an atomic Bind API.
- Re-implementing Kubernetes v1.36+ queue internals inside `frameworkext`.
- Redesigning workload-aware preemption beyond making job-level preemption honor the same
  group/instance constraints.

## Overall strategy

```text
                       ┌─────────────────────────────────────────────┐
                       │  Kubernetes Workload-Aware Scheduling       │
                       │  (KEP-4671: PodGroup queue entities, WSC)   │
                       └───────────────────▲─────────────────────────┘
                                           │ Track 3: adopt via baseline
                                           │ upgrade when GA; contribute
                                           │ generic gaps upstream
┌──────────────────────┐        ┌──────────┴───────────┐
│ Track 1              │        │ Track 2              │
│ Retry control +      │ feeds  │ Two-level gang model │
│ stable diagnosis     ├───────►│ + atomic placement   │
└──────────────────────┘        └──────────────────────┘
```

- Track 1 is a prerequisite discipline: any new admission/placement semantics built on a
  hot-looping, unaccounted dequeue path would inherit its failure modes.
- Track 2 is where the user-visible capability lands; its planner and commit barrier are
  designed to survive a later switch of the queue layer to upstream PodGroup entities.
- Track 3 defines the exit ramp: when the baseline is upgraded and KEP-4671 is adoptable,
  Track 2's queue-facing parts shrink, and its planner/policy parts ride on top.

## Track 1 — Gang retry control

**Problem.** A gang that cannot be scheduled (no matching Reservation, saturated quota, etc.)
is retried as fast as events arrive, because (a) injected siblings miss in-flight accounting
and fall back to `queueAfterBackoff`, and (b) `SchedulerPopFromBackoffQ` pops them before the
backoff expires whenever the active queue is empty. The scheduler burns CPU, re-runs
Filter/PostFilter per member, and rewrites Pod conditions that change only because the
"first failed member" changes between rounds.

**Exposure.** The millisecond-retry half requires `SchedulerPopFromBackoffQ`, which is Beta
and on by default only from Kubernetes v1.33. Deployments on older baselines, or with the
gate disabled, are paced by the ordinary Pod backoff instead: the missing gang-level retry
floor and the condition churn still exist, but at backoff cadence rather than event cadence,
so the visible symptom is stale and churny diagnostics rather than CPU burn. On such
baselines Track 1 is a correctness and UX improvement; on v1.33+ baselines with the gate on,
it is also a stability fix.

**Scope.** Track 1 does not repair the accounting bypass itself — while the injection path
exists, injected siblings still miss in-flight registration and still fall back to
`queueAfterBackoff`. Track 1 makes that miss harmless: retries are bounded, failures are
diagnosed once, and writes are stable. The bypass itself is removed in Track 2, whose
trigger-only dequeue restores standard accounting by construction. Track 1 is sequenced first
precisely because it works with the current path and needs no API change.

**Design.**

1. **Gang-level retry floor.** When a gang round fails, record a `nextAttemptAt` for the whole
   gang and apply capped exponential backoff per gang *round*, not per member. The floor is
   enforced at `PreEnqueue`, so it also parks entities that would otherwise enter the ordinary
   backoff queue and be popped early.
2. **One wake-up entry point.** All gang wake-ups (informer events, `Activate()`, timers) go
   through a single component entry, e.g. `requestGangRetry(gangID, cause)`. The entry decides
   whether a request must respect the current deadline or is authorized to bypass it.
3. **Cause-aware one-shot bypass.** Trusted state changes — PodGroup initialization, reaching
   `minMember`, membership changes, a QueueingHint matching a recorded rejector, explicit force
   retry — grant exactly one immediate-retry generation. If that round fails again, a new
   deadline is established immediately; repeated events cannot keep bypassing the floor. The
   exponential failure counter resets only on scheduling success or genuine membership change.
4. **One timer per gang.** A single de-duplicated timer per gang activates one representative
   Pod through the standard `Activate()` path when the deadline expires. Activation is only a
   wake-up signal; the representative is still selected by the standard queue.
5. **Stable, fan-out diagnostics.** Normalize the latest real scheduling failure into a
   gang-level root cause composed of stable fields (status code, failed plugin, normalized
   reason — never the first-failed member name or traversal order). Distribute the same
   `PodScheduled=False` condition to every affected pending member, applying Kubernetes'
   existing per-Pod semantic deduplication so a write happens only when that Pod's externally
   visible condition actually changes. This generalizes the parallel fan-out introduced by
   [#3087](https://github.com/koordinator-sh/koordinator/pull/3087): the fanned-out message
   describes a stable gang-level root cause instead of a round-specific first-failed member,
   and admission-stage rejections are covered as targeted by #2884 and KEP-5501.
6. **Observability first.** Ship metrics before behavior changes: gang round attempts, retry
   floor rejections, wake-up causes, one-shot bypass grants, diagnosis fan-out counts, and
   Pod `/status` write counts attributable to coscheduling.
7. **Concurrency hygiene.** Lock or atomically access the remaining unlocked gang cache
   fields — `GangGroupId`, `GangGroup`, `NetworkTopologySpec` on scheduling and event paths;
   the `HasGangInit`/`WaitTime` sites were fixed by
   [#3299](https://github.com/koordinator-sh/koordinator/pull/3299).

**Deliverables.** Feature gate `GangRetryControl` (Alpha); gang-cache extensions for retry
state; the wake-up entry point and timer; `PreEnqueue` parking; normalized diagnosis + fan-out;
metrics. No API or CRD change. Non-gang behavior unchanged.

## Track 2 — Two-level gang model and atomic whole-group placement

### API: roles and instances

Introduce a Koordinator-native `PodGroup` CRD (`scheduling.koordinator.sh/v1alpha1`) that
declares the full two-level policy in one object, as suggested in #3289:

```yaml
apiVersion: scheduling.koordinator.sh/v1alpha1
kind: PodGroup
metadata:
  name: llm-inference-pd
spec:
  roles:
  - name: prefill
    minSubGroups: 1               # minimum complete instances of this role
    subGroupSize: 4               # Pods per instance
    topology:                     # instance-scope topology constraints (#3290)
      mustGather: block
  - name: decode
    minSubGroups: 2
    subGroupSize: 2
    topology:
      mustGather: block
  groupTopology:                  # group-scope constraints (#3290)
    mustGather: spine
  groupRefs:                      # replaces the multi-annotation GangGroup assembly
  - name: other-group
```

Design rules:

- **Opt-in.** Existing `scheduling.sigs.k8s.io` PodGroups and annotation users keep today's
  behavior byte-for-byte unless they reference the new CRD.
- **Strict only.** The new CRD supports strict semantics only — all-or-nothing per group —
  which is what atomic commit assumes; `non-strict` remains available to legacy
  annotation-based groups.
- **Hierarchy validation.** Reject combinations where an instance-scope `MustGather` layer is
  coarser than the group-scope layer in `ClusterNetworkTopology`.
- **Instance identity.** Roles and instance IDs are derived from Pod labels
  (e.g. `pod-group.scheduling.koordinator.sh/role` and `/instance`), following the identity
  scheme proposed in #3289.
- **Lifecycle enforcement by default.** Topology constraints apply across the group's whole
  lifecycle, not only at initial placement: failover and scale-out Pods are anchored to the
  surviving members' domains (#3291).

### Admission by complete instances

- The counting basis is today's `waiting-and-running` match policy: both still-waiting Pods
  and already-bound members count toward instance completeness, so a partially bound instance
  is completed by its replacements rather than rebuilt from zero.
- At `PreEnqueue`, check whether the currently collected Pods can form enough complete
  instances: for role `r` with `n` complete instances, require `n >= minSubGroups` and
  `n × subGroupSize >= minMember` (minMember retained for annotation-level compatibility).
- At `Permit`, release only the selected complete instances; incomplete instances keep
  waiting (#3289).
- No `once-satisfied` policy is carried over. Stickiness emerges from the counting basis
  itself: bound instances count toward `minSubGroups`, so a group that already runs enough
  complete instances stays admitted without a dedicated flag. Each new or replacement
  instance is gated only by its own completeness — its full Pod set, with surviving bound
  members of the same instance counted.

### General whole-group planner

Generalize `FindOneNode` from "the network-topology workflow" to "the standard path for strict
gangs", as one planner contract with several implementations:

1. **Cohort construction.** Build an immutable admission cohort for each attempt from
   `minSubGroups`/`minMember`, already-bound members, and `GangGroup`
   constraints — not "every pending Pod we happen to have observed".
2. **Two-scope topology (#3290).** For each candidate group domain, check that every instance
   fits without splitting an instance subject to `MustGather`; instances may use different
   sub-domains. `PreferGather` only ranks feasible placements.
3. **Lifecycle enforcement (#3291).** Separate admission from placement: after initial
   admission, map surviving bound members' nodes onto the current `ClusterNetworkTopology`
   snapshot and place new Pods in the recovered domains. Handle missing instances (choose a
   fresh sub-domain within the group's domain), missing groups (fresh domain choice), and
   conflicting survivors (keep affected Pods pending with a clear condition).
4. **Job-level preemption** uses the same constraint checks, and reports which requirement a
   candidate domain cannot satisfy.

### Heterogeneous members (#3292)

Disaggregated inference mixes Pod shapes inside one group: across roles, Prefill and Decode
may need different GPU models or counts while sharing a `spine`; within a role, a multi-node
replica may pair a CPU-only Leader with eight-GPU Workers. The network-topology solver assumes
one shape per group, and the assumption fails at three decisions:

- **Candidate nodes.** `FindOneNode` derives node candidates from the triggering Pod's
  `PreFilter` result and clones its `CycleState` for every node, so nodes that fit other
  members are invisible to the plan and the trigger's resource requests are reused when
  filtering members that need something else.
- **Capacity.** `calculateNodeOfferSlot` tries members in order and stops at the first
  failure per node, and a single offer-slot count cannot say *which* members fit. Example: a
  `MustGather(spine)` group with `prefill-0` (8 GPUs) and `decode-0` (4 GPUs of a different
  model), where two adequately stocked nodes exist under one spine — the solver tries
  `prefill-0` first on the node that only fits `decode-0`, counts `1 + 0 < 2` slots, and
  rejects a group that is actually placeable.
- **Assignment.** `distributePods` sorts members by name after capacity was evaluated in
  network-topology-index order and fills slots without rechecking eligibility, so even a
  correct slot count can be handed to members that do not fit.

The general planner replaces the uniform-slot model with per-member feasibility:

1. **Eligibility per member.** Node candidates and filter state are computed per Pod, not
   cloned from the trigger. Results are reused across a *shape class* — a set of members the
   relevant plugins treat as equivalent (same requests, constraints, device model) — which
   keeps the cost at O(shape classes × candidate nodes) instead of O(members × nodes). Roles
   carry policy; shape classes carry scheduling equivalence, so a role with a CPU-only Leader
   and GPU Workers is two shape classes, not two roles.
2. **Placement-aware accounting.** The planner tracks which members fit which node and deducts
   resources as members are placed: a node with eight free GPUs hosts one eight-GPU member
   *or* two four-GPU members, never both. Validated member→node assignments are retained
   through the plan; there is no post-hoc redistribution by name.
3. **Preemption shares the checks.** Job-level preemption evaluates candidate domains with the
   same per-member eligibility and accounting, and reports which member requirement a domain
   cannot satisfy.

### Atomic commit

The dequeue half of this track is not new design: the inline batch scheduler
([20260708](20260708-findonenode-inline-batch-scheduling.md), behind `EnableInlineBatchSchedule`)
already schedules a whole gang from a single queue pop on the network-topology path, and Track 2
generalizes that mechanism to every gang. How one pop schedules a whole group:

- A gang attempt is initiated only by the trigger Pod, popped through the standard queue path;
  it alone is registered in-flight and carries the queue attempt state. The plan's member Pods
  are read from the gang cache (informer state) — the scheduling queue provides ordering and
  accounting, not Pod objects.
- The whole cohort is then processed inside the trigger's own scheduling cycle: PreFilter,
  Filter, Reserve and Assume for every member, Permit sequentially, then one asynchronous Bind
  goroutine per member. Siblings are never taken out of the queue by the plugin; they are
  scheduled, assumed and bound while their queue entries stay put.
- Leaving siblings queued is safe by existing invariants: scheduling cycles are serialized,
  so no sibling can be scheduled concurrently with the batch cycle; if the standard loop pops
  an already-assumed sibling before its Bind lands, upstream's `skipPodSchedule` skips assumed
  Pods, so nothing is scheduled or bound twice; once Bind writes `spec.nodeName`, the pod is
  an assigned pod and its event handler deletes it from the queue; and a binding failure
  requeues through the idempotent unschedulable path, which does not duplicate a sibling that
  is still queued.
- Accounting is therefore standard by construction: the only Pod that ever touches pop,
  in-flight registration and requeue is the trigger. On success, the trigger's
  short-circuit status is suppressed by the batch error-handler filter (no requeue, no failure
  event); on failure, the trigger returns through the standard failure handler with preemption
  suppressed, and siblings were never removed, so there is nothing to re-add.

The work specific to generalizing it:

1. The plan carries member UIDs, a PodGroup generation, and a cohort fingerprint; a required
   member disappearing or becoming ineligible invalidates the whole plan rather than silently
   shrinking the cohort.
2. Any scheduling or Reserve failure unreserves and forgets every assumed member before the
   scheduling cycle returns.
3. A commit barrier drains every member's `WaitOnPermit` and requires all results to be
   `Success` before any Bind goroutine starts.
4. On failure, the normalized gang-level root cause feeds Track 1's retry state and diagnosis
   fan-out.
5. Eventually, the `NextPod()` sibling-injection path is deleted behind this gate after
   production soak.

**Feature gates.** `GangInstanceScheduling` (API + admission) and `GangGeneralPlacement`
(general planner + atomic commit) are separate gates so profiles can adopt incrementally;
rollback is a gate flip per scheduler profile.

## Track 3 — Coexistence with upstream Kubernetes

### Adoption principles

1. **Adopt by upgrading, never by backporting.** KEP-4671's queue entities are adopted only
   through a Kubernetes baseline upgrade. Koordinator will not re-implement v1.36/v1.37 queue
   internals inside `frameworkext`.
2. **Separate Koordinator policy from queue ownership.** Keep two-level admission, topology,
   Reservation integration and diagnosis independent of the private dequeue mechanism.
   Reuse policy and planner logic where the upstream group cycle exposes suitable hooks;
   treat any missing hooks, including retry control where applicable, as adoption dependencies.
3. **Contribute generic requirements upstream.** Group-level retry/backoff and fairness guards
   are generic gaps in KEP-4671's current state; Koordinator will file and champion them.
   Two-level (role/instance) admission is a candidate follow-up to KEP-4671/KEP-5832 once
   Koordinator's CRD has production mileage. Topology constraint scopes should be aligned with
   [KEP-5732](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5732-topology-aware-workload-scheduling)
   rather than diverging privately.
4. **Migration, not forced upgrade.** Provide a mapping from supported Koordinator and legacy
   inputs to native objects, report non-equivalent policy, and keep exactly one scheduling
   owner per workload during coexistence. Start deprecation only after upstream GA and
   conformance coverage, and only for workload classes with proven parity.

### Adoption trigger

A proof of concept against the target baseline can start before the default switch. General
cutover requires that `GenericWorkload` reach GA (or at minimum default on) in the target
baseline, the PodGroup API surface be stable, and the parity tests and migration tooling
cover the population being moved. Until then, Tracks 1–2 keep serving workloads on the
existing path. A generic retry gap found in the proof of concept can be built on the native
queue path and proposed upstream independently of the cutover.

## Delivery plan and work breakdown

Each phase is independently valuable and revertible. Task sizes below are initial
contributor estimates: S (days), M (1–2 person-weeks), L (multi-week, needs design review).
The staffing assumptions, rollout milestones and release forecast are in the comparison below.

**Phase 0 — Observability and hygiene (parallel, always open)**

| Task | Size | Notes |
| --- | --- | --- |
| Gang round/attempt metrics, wake-up cause metrics, `/status` write counters | S | Unblocks A/B validation of everything below |
| Gang failure message normalization (without fan-out) | M | Immediate UX win for message-churn reports |

**Phase 1 — Track 1: retry control**

| Task | Size | Notes |
| --- | --- | --- |
| Gang-level retry state in gang cache + `PreEnqueue` parking | M | |
| Unified `requestGangRetry` entry with cause classification | M | |
| One-shot immediate-retry generations + single per-gang timer | M | |
| Diagnosis fan-out with per-Pod semantic dedup | M | Builds on Phase 0 normalization |
| Integration tests: no retry before floor under event storms; queue fairness | M | |

**Phase 2 — Track 2a: API and admission**

| Task | Size | Notes |
| --- | --- | --- |
| `PodGroup` CRD (`scheduling.koordinator.sh/v1alpha1`) + validation + controller | M | |
| Role/instance identity from labels; cohort collection | M | |
| Instance-complete `PreEnqueue`/`Permit` gating (#3289) | M | |
| Docs + e2e for two-level admission | S | Good first issue follow-ups |

**Phase 3 — Track 2b: general planner and atomic commit**

| Task | Size | Notes |
| --- | --- | --- |
| Cohort construction with fingerprint/UID validation | L | |
| Per-Pod eligibility + shared-resource accounting (#3292) | L | |
| Two-scope topology constraints (#3290) | L | Extends existing solver |
| Plan invalidation + full unreserve/forget cleanup | M | Hardens 20260708 batch path |
| Permit commit barrier for strict gangs | M | |
| Replace `NextPod` injection behind gate; delete after soak | M | |

**Phase 4 — Track 2c: lifecycle enforcement**

| Task | Size | Notes |
| --- | --- | --- |
| Domain recovery from surviving members (#3291) | M | Depends on Phase 3 |
| Conflict reporting for lifecycle placement | S | |
| Job-level preemption honors group/instance constraints | M | |

**Phase 5 — Track 3: convergence (event-driven)**

| Task | Size | Notes |
| --- | --- | --- |
| Upstream gap issues: group retry/backoff, fairness (KEP-4671 follow-ups) | S (per issue) | Community work, not code |
| Native strict-gang proof of concept | M | Before cutover; see the [v1.38 work breakdown](20261223-kubernetes-v138-coscheduling-adoption.md#implementation-and-validation) |
| Baseline upgrade plan when triggers fire | L | Separate proposal |
| PodGroup mapping + migration tooling | L | Verify behavior parity per workload class |

**Ways to participate.** Every phase has S-sized entry points (metrics, validation tests,
label-identity helpers, conflict reporting). The planner phases need design reviews first —
contributions there start from the test matrix in the next section, which is itself a
contribution opportunity (writing the failure-shape fixtures). A tracking umbrella issue will
link each task as a standalone issue with the `area/coscheduling` + `good-first-issue` labels
where applicable.

### Effort and calendar comparison

**Different milestones.** Staged delivery retains supported legacy behavior and passes
Track 1 retry/diagnostics and Track 2 (#3289–#3292) acceptance tests, including the pre-Bind
barrier. A later milestone adds upstream queue ownership, migration and rollback. The direct
alternative rebases all Koordinator components to v1.38 and proves one native two-level
workload with its required Koordinator plugins on a profile from that baseline. It accepts
upstream per-Pod binding and does not forecast migration or a production release.

**Staged planning basis.** Week 1 starts when two effective full-time engineers familiar with
the scheduler are assigned, a maintainer can review each week, and CI and a test cluster are
available. One person-week is five working days; reviews and active test work are included in
package effort. Split queue/framework work from API/controller and test work where possible.
The calendar ranges allow for integration handoffs and at least two calendar weeks of canary
observation; time spent observing without active work is not person-week effort. The estimates
are planning ranges, not measured delivery rates. They exclude external merge, release and
workload-drain delays, and new upstream API/framework implementation that has not been scoped.

| Staged delivery package | Person-weeks | Scope |
| --- | ---: | --- |
| Phase 0: instrumentation and normalization | 2–3 | Baselines for retries, diagnosis and status writes |
| Phase 1: retry and diagnosis | 6–9 | Retry state, wakeup control, fan-out and queue-fairness tests |
| Phase 2: API and admission | 4–7 | CRD, controller, member identity and complete-instance gating |
| Phase 3: planner and commit | 13–20 | Cohort construction, heterogeneous and nested-topology planner, barrier, rollback and dequeue transition |
| Phase 4: lifecycle and preemption | 4–7 | Surviving-member domain recovery, conflict reporting and constraint-aware preemption |
| Cross-phase release qualification | 3–5 | Parity matrix, scalability runs and upgrade/rollback rehearsal; excludes package-level tests |
| **Feature milestone subtotal** | **32–51** | Steady-state operation on the current baseline |
| Phase 5: upstream convergence, incremental | 10–16 | Baseline and native-cycle fit (4–6), API/producer migration (4–6), cutover qualification (2–4); assumes the Phase 2–4 policy can be reused and upstream adoption dependencies are ready |
| **Staged total through convergence** | **42–67** | Count the baseline change and second migration once, in Phase 5 |

| Staged milestone from staffed start | Calendar and acceptance |
| --- | --- |
| Week 2: establish baseline | Confirm retry/diagnosis fixtures and participant owners; start API work alongside Track 1. |
| First independently useful result | **Weeks 5–7:** Track 1 canary passes retry-floor, event-storm and diagnostic tests without changing membership inputs. |
| Intermediate gate | **Weeks 10–15:** two-level admission and planner slice pass complete-instance, nested-topology and heterogeneous placement fixtures; lifecycle and preemption integration follow. |
| First release candidate | **32–51 person-weeks; weeks 18–28.** Track 2 planner → lifecycle and preemption → release qualification is the critical path. |
| Convergence and cutover | **42–67 person-weeks total.** Allow **8–12 more calendar weeks** from the later of feature readiness and upstream adoption readiness, assuming the same staffing continues. If upstream is ready by the feature milestone, this projects to weeks **26–40**; upstream waiting is not bounded by this plan. |

As a capacity check, 32–51 person-weeks at two full-time contributors is 16–25.5 calendar
weeks before calendar-only allowances. Staged phase ranges overlap; do not add them as
elapsed durations.

**Direct v1.38 effort.** Budget **6–10 person-weeks**: **5–8** for the required full Koordinator
rebase and **1–2** for integrated workload validation. The rebase includes **3–5** for the
scheduler (including a **1 person-week** cap for the initial check) and **2–3** for the other
components. The [direct-route breakdown](20261223-kubernetes-v138-coscheduling-adoption.md#implementation-and-validation)
assumes no new scheduler hooks. Estimate structural blockers separately; controller
automation, legacy migration and production rollout are out of scope.

## Testing plan

The matrix below applies to the staged tracks. The direct route uses the
[native workload and plugin acceptance checks](20261223-kubernetes-v138-coscheduling-adoption.md#implementation-and-validation).

- **Unit:** retry floor cannot be bypassed by event storms or early backoff pops; one-shot
  bypass grants exactly one round; one timer per gang; instance-complete admission counting;
  cohort fingerprint invalidation; per-Pod capacity accounting (the 8-GPU vs 2×4-GPU fixture
  from #3292); two-scope topology (the spine/block fixture from #3290); lifecycle recovery
  (the failover fixture from #3291); commit barrier failure cleanup.
- **Integration:** long-unschedulable gangs retry at the configured cadence with no in-flight
  misses; 4-Pod/minMember=3 group admits without stranding the 4th member; partial async Bind
  failure re-queues only unbound members; fairness — large unschedulable gangs do not starve
  unrelated Pods.
- **Scalability:** reuse the [scheduler scalability test harness](/docs/proposals/20260609-scheduler-scalability-test-harness.md)
  to compare scheduler throughput and queue latency with gangs enabled.
- **A/B in user clusters:** gang attempt rate, `/status` write rate, diagnosis fan-out counts,
  and gang success latency compared before/after each gate flip.

## Success criteria

- Failed gangs retry no faster than the configured floor; each trusted state change grants at
  most one immediate retry.
- No gang member fails queue-accounting lookups (`in flight Pod isn't found` disappears from
  logs); direct sibling injection is zero once `GangGeneralPlacement` is on.
- Groups are admitted only by complete instances where two-level policy is declared.
- Every affected Pod observes the latest stable gang failure without waiting for its own
  dequeue.
- Pod `/status` writes scale with condition changes, not with scheduling-loop rate.
- Non-gang queue latency and throughput show no measurable regression.
- The upstream group cycle can replace the private dequeue path without dropping supported
  legacy behavior or forking a second group cycle; the API mapping and parity gates below
  determine when a workload can switch.

## Risks and mitigations

| Risk | Mitigation |
| --- | --- |
| Third gang API (sigs PodGroup, annotations, Koordinator CRD) confuses users | Opt-in CRD, one clear migration doc, legacy paths frozen (not removed) until Track 3 lands |
| Upstream PodGroup evolves incompatibly with our two-level model | Align early: file instance-semantics discussions under KEP-4671/KEP-5832 in Phase 5's issue track before API freeze of the CRD beyond Alpha |
| General planner is computationally expensive on large gangs | Cohort bounding via minSubGroups, planner budget with partial-fit fallback to `PreferGather`, scalability harness in CI |
| `NextPod` removal regressions for non-topology strict gangs | Per-profile gates, extended soak, keep old path until metrics prove parity |
| Contributor bandwidth | Phased S/M task decomposition, fixture-first onboarding, umbrella tracking issue |

## Alternatives considered

- **Wait for upstream GA and adopt only then.** Not sufficient on its own: upstream maturity
  does not establish behavior parity, and the community's inference requirements (#3289–#3292)
  need a delivery path independent of that milestone.
- **Backport v1.36 queue mechanisms into `frameworkext`.** Rejected: requires private queue
  state access or fork-level changes, and is discarded wholesale upon baseline upgrade.
- **Point-fix each community issue independently.** Rejected: all four share one root
  abstraction change (two-level groups + joint atomic placement); point fixes would duplicate
  cohort/planner logic four times.
- **Suppress only the status-write amplification.** Rejected: reduces API load but keeps the
  scheduler hot loop and queue unfairness.

### Direct adoption of Kubernetes v1.38

Kubernetes v1.38 can own gang queueing, placement and binding. Rebase all Koordinator
components together, then run a manifest-based native two-level workload on the rebased
scheduler with the plugins that workload actually needs. Accept native per-Pod binding,
without a custom barrier, planner or workload controller. The
[v1.38 adoption proposal](20261223-kubernetes-v138-coscheduling-adoption.md) gives the API
mapping and proof criteria; migration and a production rollout are separate decisions.

## References

- Community issues: [#3289](https://github.com/koordinator-sh/koordinator/issues/3289),
  [#3290](https://github.com/koordinator-sh/koordinator/issues/3290),
  [#3291](https://github.com/koordinator-sh/koordinator/issues/3291),
  [#3292](https://github.com/koordinator-sh/koordinator/issues/3292),
  [#2856](https://github.com/koordinator-sh/koordinator/issues/2856),
  [#2884](https://github.com/koordinator-sh/koordinator/issues/2884),
  [#3088](https://github.com/koordinator-sh/koordinator/issues/3088),
  [#2966](https://github.com/koordinator-sh/koordinator/issues/2966),
  [#2559](https://github.com/koordinator-sh/koordinator/issues/2559),
  [#1701](https://github.com/koordinator-sh/koordinator/issues/1701).
- Kubernetes: [KEP-4671 Gang Scheduling using Workload Object](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/4671-gang-scheduling),
  [KEP-5832 Decouple PodGroup from Workload API](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5832-decouple-podgroup-api),
  [KEP-5732 Topology-Aware Workload Scheduling](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5732-topology-aware-workload-scheduling),
  [KEP-5501 Reflect PreEnqueue rejections in Pod status](https://github.com/kubernetes/enhancements/blob/master/keps/sig-scheduling/5501-reflect-preenqueue-rejections-in-pod-status/README.md),
  [KEP-4247 QueueingHints](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/4247-queueinghint),
  [KEP-5142 SchedulerPopFromBackoffQ](https://github.com/kubernetes/enhancements/tree/master/keps/sig-scheduling/5142-pop-backoffq-when-activeq-empty),
  [Kubernetes v1.38 Workload-Aware Scheduling blog](https://kubernetes.io/blog/2026/kubernetes-v1-38-workload-aware-scheduling/).
- Prior Koordinator proposals: [Gang scheduling (2022)](20220901-gang-scheduling.md),
  [Network-topology-aware scheduling](20250611-networktopology-aware-scheduling.md),
  [FindOneNode inline batch scheduling](20260708-findonenode-inline-batch-scheduling.md),
  [Scheduler scalability test harness](/docs/proposals/20260609-scheduler-scalability-test-harness.md).

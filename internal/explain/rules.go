package explain

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
	"github.com/ruslanpylypiuk/LLM-Warmer/internal/coldstart"
)

// WarmingTaint is the startup taint placement removes once a node holds its caches' models (api.md, The warming taint).
const WarmingTaint = "modelwarm.io/warming"

// maxImages is the most images a ModelCache lists (spec.images, MaxItems).
const maxImages = 2

const eventsKept = "the API server keeps events for an hour"

// The rules for a pod that is Ready, one per phase of its timeline.

func scheduling(v *view) *Finding {
	d := v.phases[coldstart.PhaseScheduling]
	if d < slowScheduling {
		return nil
	}
	f := &Finding{Phase: string(coldstart.PhaseScheduling), Cost: d, What: "the pod waited " + dur(d) + " for a node"}
	e := latest(v.Events, reason("FailedScheduling"))
	if e == nil {
		f.Why = "unknown: the scheduler's events are gone, as " + eventsKept
		f.Next = "run mwctl explain while a pod waits, or within an hour of its start"
		return f
	}
	f.Evidence = []string{"event FailedScheduling: " + e.Message}
	f.Why, f.Next = v.schedulerSays(e.Message)
	if !v.model || !strings.Contains(e.Message, "taint") {
		return f
	}
	// The node's copy verified while the pod waited ties the wait to the warming taint, which the message does not name.
	// The minute after scheduling is a judgement: the taint goes soon after the copy verifies, and the scheduler retries.
	node, created := v.Pod.Spec.NodeName, v.Timeline.Created
	scheduled := created.Add(d)
	rs := v.revStatus(node)
	if rs == nil || rs.VerifiedAt == nil || rs.VerifiedAt.Time.Before(created) || rs.VerifiedAt.Time.After(scheduled.Add(time.Minute)) {
		f.Why += ". The message does not name the taint"
		return f
	}
	f.Why += ". Likely the warming taint of a node that was fetching the model, which the message does not name"
	f.Evidence = append(f.Evidence, fmt.Sprintf("NodeCache %s: revision %s verified %s the pod was scheduled",
		node, rs.Name, relative(rs.VerifiedAt.Time, scheduled)))
	f.Next = "nothing to change for a new node: the taint keeps pods off it until it holds the model, so they start warm " +
		"(quickstart 13). A pod finds a node at once while one that holds the model has room for it"
	return f
}

func imagePull(v *view) *Finding {
	d := v.phases[coldstart.PhaseImagePull]
	if d < slowPull {
		return nil
	}
	c := v.Timeline.Container
	f := &Finding{Phase: string(coldstart.PhaseImagePull), Cost: d,
		What:     fmt.Sprintf("the kubelet pulled the image of container %s for %s", c, dur(d)),
		Evidence: []string{v.sources[coldstart.PhaseImagePull]}}
	why, ev, next := v.imageAdvice(c)
	f.Why, f.Next = why, next
	f.Evidence = append(f.Evidence, ev...)
	return f
}

func podSetup(v *view) *Finding {
	d := v.phases[coldstart.PhasePodSetup]
	if d < slowSetup {
		return nil
	}
	c := v.Timeline.Container
	f := &Finding{Phase: string(coldstart.PhasePodSetup), Cost: d,
		What: fmt.Sprintf("%s passed from scheduling to the start of container %s, beside the image pull and init containers", dur(d), c)}
	if s := v.containerStatus(c); s != nil && s.RestartCount > 0 {
		f.Why = "it includes the container's earlier runs: it restarted " + times(s.RestartCount)
		if t := s.LastTerminationState.Terminated; t != nil {
			f.Evidence = append(f.Evidence, fmt.Sprintf("container %s: last run ended %s, exit code %d", c, t.Reason, t.ExitCode))
		}
		f.Next = fmt.Sprintf("see why it exited: kubectl -n %s logs %s -c %s --previous", v.Pod.Namespace, v.Pod.Name, c)
		return f
	}
	if e := latest(v.Events, reason("FailedMount")); e != nil {
		f.Evidence = append(f.Evidence, "event FailedMount: "+e.Message)
		why, ev, next := v.mountCause(e.Message, false)
		f.Why, f.Next = why, next
		f.Evidence = append(f.Evidence, ev...)
		return f
	}
	f.Why = "unknown: no volume failed to mount, and pod-setup also covers the pod's sandbox and the container's creation. " +
		"A mount that failed would have left an event, and " + eventsKept
	f.Next = "kubectl -n " + v.Pod.Namespace + " describe pod " + v.Pod.Name
	return f
}

func modelDownload(v *view) *Finding {
	d := v.phases[coldstart.PhaseModelDownload]
	if d <= 0 {
		return nil
	}
	f := &Finding{Phase: string(coldstart.PhaseModelDownload), Cost: d,
		What: "the engine downloaded the weights for " + dur(d), Evidence: []string{v.sources[coldstart.PhaseModelDownload]}}
	if modelVolume(&v.Pod) == nil {
		f.Why = "the pod has no ModelWarm model, so the engine fetched the weights itself"
		f.Next = "cache the model in a ModelCache and name it in the pod's modelwarm.io/cache annotation, so the node holds " +
			"the files before the pod starts (quickstart 4 and 6)"
		return f
	}
	f.Why = "likely the engine's model argument does not point at the mounted model, so it fetched the weights itself"
	f.Next = `point the engine at the mounted model: args: ["$(MODELWARM_MODEL_PATH)", ...] (quickstart 6)`
	return f
}

func weightLoad(v *view) *Finding {
	d := v.phases[coldstart.PhaseWeightLoad]
	if d < slowLoad {
		return nil
	}
	node := v.Pod.Spec.NodeName
	f := &Finding{Phase: string(coldstart.PhaseWeightLoad), Cost: d, Evidence: []string{v.sources[coldstart.PhaseWeightLoad]}}
	if b := v.modelBytes(); b > 0 {
		r := float64(b) / d.Seconds()
		if r >= ramRate {
			return nil
		}
		f.What = fmt.Sprintf("the engine loaded the weights for %s: %s at %s, slower than from RAM", dur(d), gb(b), rate(r))
	} else {
		f.What = "the engine loaded the weights for " + dur(d)
	}
	if !v.model {
		f.Why = "likely from disk or the network: from RAM, the baseline's 15.24 GB loaded in 1.8 s"
		f.Next = "a ModelCache with warm: OnMount reads the weights into the node's RAM when the pod mounts them (quickstart 4 and 6)"
		return f
	}
	f.Evidence = append(f.Evidence, v.revEvidence(node)...)
	warm, from := v.warmPolicy(node)
	switch warm {
	case "":
		f.Why = "unknown: neither the ModelCache nor the node's NodeCache was read, so whether the model was warmed is not known"
		f.Next = "read the cache's spec.warm: kubectl -n " + v.Pod.Namespace + " get modelcache " + v.cacheName() + " -o yaml"
	case v1alpha1.WarmNone:
		f.Why = "the weights came from disk: " + from + " says warm: None, so the agent did not read them into RAM at the mount"
		f.Next = v.patchCache("warm", `"OnMount"`)
	default:
		e := latest(v.NodeEvents, func(e corev1.Event) bool {
			return (e.Reason == "Warmed" || e.Reason == "WarmFailed") && strings.Contains(e.Message, v.revision) &&
				!eventTime(e).Before(v.Pod.CreationTimestamp.Time)
		})
		switch {
		case e == nil:
			f.Why = "unknown: warm is OnMount, and no Warmed or WarmFailed event of the revision on node " + node +
				" since the pod was created was found, as " + eventsKept + " and they may not be readable"
			f.Next = "run mwctl explain within an hour of a slow start, with access to events in the default namespace"
		case e.Reason == "WarmFailed":
			f.Evidence = append(f.Evidence, "event WarmFailed at "+eventTime(*e).UTC().Format(time.RFC3339)+": "+e.Message)
			f.Why = "the warm of the model on node " + node + " failed, so the engine read the weights from disk"
			f.Next = "the agent warms again at the next mount; its log on node " + node + " says why the warm failed"
		default:
			f.Evidence = append(f.Evidence, fmt.Sprintf("event Warmed at %s, the pod Ready at %s: %s",
				eventTime(*e).UTC().Format(time.RFC3339), v.Timeline.Ready.UTC().Format(time.RFC3339), e.Message))
			f.Why = "likely the warm had not finished when the engine read the weights: it starts at the mount and races the engine's start"
			f.Next = "the warm reads at the store disk's speed"
			if nc := v.nodeCache(node); nc != nil && nc.Status.IO != nil && nc.Status.IO.DiskReadBps > 0 {
				f.Next += fmt.Sprintf(", %s on node %s (NodeCache io.diskReadBps)", rate(float64(nc.Status.IO.DiskReadBps)), node)
			}
			f.Next += ": a faster store disk, or a pod whose engine reads its weights later, leaves it time to finish"
		}
	}
	return f
}

func compile(v *view) *Finding {
	d := v.phases[coldstart.PhaseCompile]
	if d < slowCompile {
		return nil
	}
	node := v.Pod.Spec.NodeName
	f := &Finding{Phase: string(coldstart.PhaseCompile), Cost: d, What: "the engine compiled for " + dur(d),
		Evidence: []string{v.sources[coldstart.PhaseCompile]}}
	result, msg, ok := v.compileResult()
	switch {
	case ok:
		f.Evidence = append(f.Evidence, fmt.Sprintf("condition %s: %s %s", v1alpha1.CompileCacheGate, result, msg))
		switch result {
		case "hit":
			return nil
		case "captured", "miss":
			f.Why = fmt.Sprintf("the pod started with an empty compile cache: no tree of its key was on node %s yet (result %s)", node, result)
			f.Next = "nothing to change: the next pod with the same image, arguments, service account and GPU on node " + node +
				" starts from the tree (quickstart 11)"
		case "stale":
			f.Why = "the pod started from a tree that did not hold what it compiled, so it compiled again (result stale), and the tree was removed"
			f.Next = "nothing to change once: the next pod captures a new tree. If every start is stale, the engine's compile output " +
				"differs between starts (decision 0003)"
		case "skipped":
			f.Why = "the pod cannot be captured, so its compile cache stays empty (result skipped): " + msg
			f.Next = "make the pod capturable: its engine image pinned by digest, a readinessProbe, no other container mounting " +
				"the volume, and no shared process namespace (quickstart 11)"
		case "refused":
			f.Why = "the capture was refused, so no tree is kept for the next pod. The controller says: " + msg
			f.Next = "the message names the rule the capture broke (docs/api.md, the gate and the controller)"
			if strings.Contains(msg, "no non-empty file") {
				f.Next = "the engine wrote no compile output into the volume: keep the VLLM_CACHE_ROOT and TRITON_CACHE_DIR the webhook " +
					"sets, which point into /var/cache/modelwarm (quickstart 11)"
			}
		case "timeout":
			f.Why = "no tree is kept for the next pod: the agent did not answer the capture within compileCache.captureTimeout " +
				"(30s by default)"
			f.Next = "kubectl get nodecache " + node + " -o yaml shows the agent's captures; the next pod of the key tries again"
		default:
			f.Why = fmt.Sprintf("the compile cache did not help: result %s: %s", result, msg)
			f.Next = "only a pod that ends captured leaves a tree for the next one: see the result's message"
		}
	case v.hasCompileVolume():
		f.Why = "unknown: the pod has a compile cache volume and no result yet"
		f.Next = "wait for the controller to record the result as the reason of the pod's " + v1alpha1.CompileCacheGate + " condition"
	case !v.model:
		f.Why = "the engine compiles at every start: the pod keeps no compile cache"
		f.Next = "ModelWarm's compile cache keeps what vLLM compiled on the node, for the next pod of the same key (quickstart 11)"
	case v.Cache == nil:
		f.Why = "unknown whether the compile cache is on: the pod has no compile cache volume, and its ModelCache was not read"
		f.Next = "read the cache's spec.compileCache: kubectl -n " + v.Pod.Namespace + " get modelcache " + v.cacheName() + " -o yaml"
	case v.Cache.Spec.CompileCache != v1alpha1.CompileCacheCapture:
		f.Why = "ModelCache " + v.Cache.Name + " says compileCache: None, so the pod has no compile cache and the engine compiles at every start"
		f.Next = v.patchCache("compileCache", `"Capture"`) + ", with the operator's compileCache.enabled (quickstart 11)"
	default:
		if c := v.cacheCondition("CompileCache"); c != nil && c.Status == metav1.ConditionFalse {
			f.Evidence = append(f.Evidence, fmt.Sprintf("ModelCache %s: CompileCache=False %s: %s", v.Cache.Name, c.Reason, c.Message))
			f.Why = "ModelCache " + v.Cache.Name + " asks for the compile cache, and its namespace was left out: " + c.Message
			f.Next = "at most 8 namespaces keep compile caches of one revision: the namespace gets in when one of them opts out"
			break
		}
		f.Why = "likely the pod was created before ModelCache " + v.Cache.Name + " opted in, or the operator has compileCache.enabled " +
			"off: the pod has no compile cache volume"
		f.Next = "restart the pod's workload, as with kubectl rollout restart, so its pods get the volume (quickstart 11)"
	}
	return f
}

func readyWait(v *view) *Finding {
	d := v.phases[coldstart.PhaseReadyWait]
	if d < slowReadyWait {
		return nil
	}
	c := v.Timeline.Container
	f := &Finding{Phase: string(coldstart.PhaseReadyWait), Cost: d}
	if !slices.ContainsFunc(coldstart.MarkerPhases, func(p coldstart.Phase) bool { _, ok := v.phases[p]; return ok }) {
		f.What = fmt.Sprintf("%s passed from the start of container %s to Ready, which mwctl could not split", dur(d), c)
		switch {
		case slices.ContainsFunc(v.Unread, func(s string) bool { return strings.HasPrefix(s, "the engine's log") }):
			f.Why = "unknown: the engine's log was not read"
		case v.phases[coldstart.PhaseRuntimeImport] > 0:
			f.Why = "unknown: the engine's log has none of the markers mwctl reads"
		default:
			f.Why = "unknown: mwctl reads the start of vLLM only, from its log, and found no vLLM in container " + c
		}
		f.Next = "if the container runs vLLM, run mwctl explain --engine vllm with the right to read its log; otherwise the engine's own log tells its start"
		return f
	}
	f.What = fmt.Sprintf("Ready came %s after the engine's last log marker", dur(d))
	if result, msg, ok := v.compileResult(); ok && result == "timeout" {
		f.Evidence = []string{fmt.Sprintf("condition %s: timeout %s", v1alpha1.CompileCacheGate, msg)}
		f.Why = "the compile cache gate held the pod until compileCache.captureTimeout, as no answer came from node " + v.Pod.Spec.NodeName
		f.Next = "the agent's log on node " + v.Pod.Spec.NodeName + " says why it did not answer"
		return f
	}
	probe := (*corev1.Probe)(nil)
	if s := v.containerSpec(c); s != nil {
		probe = s.ReadinessProbe
	}
	if probe == nil {
		f.Why = "unknown: container " + c + " has no readinessProbe"
		f.Next = "kubectl -n " + v.Pod.Namespace + " describe pod " + v.Pod.Name
		return f
	}
	period := time.Duration(max(probe.PeriodSeconds, 1)) * time.Second
	delay := time.Duration(probe.InitialDelaySeconds) * time.Second
	var engine time.Duration // the container's start to the engine's last marker
	for _, p := range append(slices.Clone(coldstart.EnginePhases), coldstart.PhaseEngineOther) {
		engine += v.phases[p]
	}
	f.Evidence = []string{fmt.Sprintf("container %s: readinessProbe initialDelaySeconds %d, periodSeconds %d, successThreshold %d",
		c, probe.InitialDelaySeconds, probe.PeriodSeconds, probe.SuccessThreshold)}
	if e := latest(v.Events, ofContainer(c, "Unhealthy")); e != nil {
		f.Evidence = append(f.Evidence, "event Unhealthy"+count(*e)+": "+e.Message)
	}
	lag := period * time.Duration(max(probe.SuccessThreshold, 1))
	f.Next = "probe every second with a high failureThreshold rather than a delay: periodSeconds: 1, failureThreshold: 600 (quickstart 6)"
	switch {
	case delay > engine:
		f.Why = fmt.Sprintf("likely the readiness probe's initialDelaySeconds: it first ran %s after the start, %s after the engine's last marker",
			dur(delay), dur(delay-engine))
	case lag >= d:
		f.Why = fmt.Sprintf("likely the readiness probe's period: Ready can come up to %s after the engine serves", dur(lag))
	default:
		f.Why = fmt.Sprintf("unknown: the probe settings explain at most %s of it, so the engine began to serve after its last log marker", dur(lag))
		f.Next = "the engine's log after its last marker says what it did"
	}
	return f
}

// The rules for a pod that is not Ready yet.

func unscheduled(v *view) *Finding {
	c := v.podCondition(corev1.PodScheduled)
	if v.Pod.Spec.NodeName != "" || c == nil || c.Status != corev1.ConditionFalse {
		return nil
	}
	d := v.since(v.Pod.CreationTimestamp.Time)
	f := &Finding{Phase: string(coldstart.PhaseScheduling), Cost: d, What: "the pod has waited " + dur(d) + " for a node",
		Evidence: []string{fmt.Sprintf("condition PodScheduled=False %s: %s", c.Reason, c.Message)}}
	f.Why, f.Next = v.schedulerSays(c.Message)
	if !v.model {
		return f
	}
	f.Evidence = append(f.Evidence, v.cacheEvidence()...)
	if r := v.cacheCondition("Ready"); r != nil && r.Reason == "NoNodes" {
		f.Why += ". ModelCache " + v.Cache.Name + " has no node that can take a model (NoNodes), and the webhook gave the pod the cache's node selector"
		f.Next = "label the nodes that should hold the model with the cache's placement.nodeSelector " +
			labels.Set(v.Cache.Spec.Placement.NodeSelector).String() + ", or change the selector"
	}
	var warming []string
	for _, n := range v.Nodes {
		if slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool { return t.Key == WarmingTaint }) {
			warming = append(warming, n.Name)
			f.Evidence = append(f.Evidence, "node "+n.Name+" has the taint "+WarmingTaint)
			f.Evidence = append(f.Evidence, v.revEvidence(n.Name)...)
		}
	}
	if len(warming) > 0 {
		f.Why += fmt.Sprintf(". Node %s, which the cache selects, keeps the warming taint until it holds the model", strings.Join(warming, ", "))
		f.Next = "wait: the controller removes the taint once the node holds the model and, with image warming, the images it lists. " +
			"kubectl get nodecache " + warming[0] + " shows the fetch"
	}
	return f
}

func mountWait(v *view) *Finding {
	if v.Pod.Spec.NodeName == "" || v.started() {
		return nil
	}
	e := latest(v.Events, reason("FailedMount"))
	if e == nil {
		return nil
	}
	// The kubelet pulls images once the volumes are mounted.
	if p := latest(v.Events, reason("Pulling", "Pulled")); p != nil && !eventTime(*p).Before(eventTime(*e)) {
		return nil
	}
	d := v.since(v.scheduledAt())
	f := &Finding{Phase: string(coldstart.PhasePodSetup), Cost: d,
		What:     fmt.Sprintf("the pod has waited %s on node %s for its volumes", dur(d), v.Pod.Spec.NodeName),
		Evidence: []string{"event FailedMount" + count(*e) + ": " + e.Message}}
	why, ev, next := v.mountCause(e.Message, true)
	f.Why, f.Next = why, next
	f.Evidence = append(f.Evidence, ev...)
	return f
}

func containerWaiting(v *view) *Finding {
	for _, s := range slices.Concat(v.Pod.Status.InitContainerStatuses, v.Pod.Status.ContainerStatuses) {
		w := s.State.Waiting
		if w == nil || w.Reason == "" || w.Reason == "ContainerCreating" || w.Reason == "PodInitializing" {
			continue
		}
		d := v.since(v.scheduledAt())
		f := &Finding{Phase: "container", Cost: d, What: fmt.Sprintf("container %s waits: %s", s.Name, w.Reason),
			Evidence: []string{fmt.Sprintf("container %s: waiting %s: %s", s.Name, w.Reason, w.Message)}, Why: w.Message}
		switch w.Reason {
		case "ErrImagePull", "ImagePullBackOff", "InvalidImageName":
			f.Next = "check the image's name, and that the node may pull it, with imagePullSecrets if the registry needs them"
		case "CrashLoopBackOff":
			if t := s.LastTerminationState.Terminated; t != nil {
				f.Why = fmt.Sprintf("it exits: its last run ended %s with exit code %d", t.Reason, t.ExitCode)
			}
			f.Next = fmt.Sprintf("see why it exits: kubectl -n %s logs %s -c %s --previous", v.Pod.Namespace, v.Pod.Name, s.Name)
		default:
			f.Next = "kubectl -n " + v.Pod.Namespace + " describe pod " + v.Pod.Name
		}
		if f.Why == "" {
			f.Why = "unknown: the kubelet gave no message"
		}
		return f
	}
	return nil
}

func pulling(v *view) *Finding {
	if v.started() {
		return nil
	}
	e := latest(v.Events, reason("Pulling"))
	if e == nil {
		return nil
	}
	c := strings.TrimSuffix(strings.TrimPrefix(e.InvolvedObject.FieldPath, "spec.containers{"), "}")
	if done := latest(v.Events, ofContainer(c, "Pulled", "Failed")); done != nil && !eventTime(*done).Before(eventTime(*e)) {
		return nil
	}
	// containerWaiting tells a pull that failed.
	if s := v.containerStatus(c); s != nil && s.State.Waiting != nil && s.State.Waiting.Reason != "ContainerCreating" {
		return nil
	}
	d := v.since(eventTime(*e))
	f := &Finding{Phase: string(coldstart.PhaseImagePull), Cost: d,
		What:     fmt.Sprintf("the kubelet has pulled the image of container %s for %s", c, dur(d)),
		Evidence: []string{"event Pulling: " + e.Message}}
	why, ev, next := v.imageAdvice(c)
	f.Why, f.Next = why, next
	f.Evidence = append(f.Evidence, ev...)
	return f
}

func notReady(v *view) *Finding {
	s := v.containerStatus(v.Container)
	if s == nil || s.State.Running == nil {
		return nil
	}
	if _, ok := coldstart.ReadyAt(&v.Pod); ok {
		return nil
	}
	if cr := v.podCondition(corev1.ContainersReady); cr != nil && cr.Status == corev1.ConditionTrue && v.gated() {
		d := v.since(cr.LastTransitionTime.Time)
		f := &Finding{Phase: string(coldstart.PhaseReadyWait), Cost: d,
			What:     "the containers are ready, and the pod has waited " + dur(d) + " at the compile cache gate",
			Evidence: []string{"readiness gate " + v1alpha1.CompileCacheGate + " has no True condition"}}
		if d > 2*captureTimeout {
			f.Why = fmt.Sprintf("no result after twice the default compileCache.captureTimeout of %s: likely no ModelWarm controller replica runs, "+
				"as a gated pod stays not Ready without one", captureTimeout)
			f.Next = "check that the ModelWarm controller runs: kubectl get deploy -A -l app.kubernetes.io/name=modelwarm-controller"
		} else {
			f.Why = "the node's agent is capturing the pod's compile cache volume: the gate opens with its answer, or after compileCache.captureTimeout"
			f.Next = "wait"
		}
		return f
	}
	d := v.since(s.State.Running.StartedAt.Time)
	f := &Finding{Phase: "running", Cost: d, What: fmt.Sprintf("container %s has run for %s and is not Ready", v.Container, dur(d))}
	if e := latest(v.Events, ofContainer(v.Container, "Unhealthy")); e != nil {
		f.Evidence = []string{"event Unhealthy" + count(*e) + ": " + e.Message}
		f.Why = "its readiness probe fails: the engine does not serve yet, or the probe asks for the wrong thing"
	} else {
		f.Why = "unknown: the engine may still be starting, or its readiness probe has not run yet"
	}
	f.Next = "vLLM took about 100 s from its container's start to Ready on the baseline's GPU node. Run mwctl explain again " +
		"once the pod is Ready, for the engine's phases from its log"
	return f
}

// Causes the rules share.

func times(n int32) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}

// count says how often the kubelet repeated an event, when it did.
func count(e corev1.Event) string {
	if e.Count <= 1 {
		return ""
	}
	return " (" + times(e.Count) + ")"
}

// schedulerSays reads the scheduler's message: why no node fit, and what to do about each reason it gives.
func (v *view) schedulerSays(msg string) (string, string) {
	var next []string
	if strings.Contains(msg, "Insufficient") {
		next = append(next, "free the resource the scheduler names, or add a node that has it")
	}
	if strings.Contains(msg, "didn't match Pod's node affinity/selector") {
		if v.model {
			next = append(next, "the webhook gave the pod ModelCache "+v.cacheName()+"'s placement.nodeSelector: label the nodes that should run it, or change the selector")
		} else {
			next = append(next, "check the pod's nodeSelector and affinity against the nodes' labels")
		}
	}
	if strings.Contains(msg, "taint") {
		next = append(next, "kubectl describe nodes shows each node's taints: tolerate the taint, or wait until it is removed")
	}
	if len(next) == 0 {
		next = append(next, "kubectl -n "+v.Pod.Namespace+" describe pod "+v.Pod.Name)
	}
	return "no node fit, as the scheduler says: " + strings.TrimSuffix(msg, "."), strings.Join(next, "; ")
}

// imageAdvice says why a container's image was not on the node ahead of the pod, and how to have it there.
func (v *view) imageAdvice(container string) (why string, evidence []string, next string) {
	node := v.Pod.Spec.NodeName
	why = "the image was not on node " + node
	ref := v.imageRef(container)
	if !v.model {
		return why, nil, "pre-pull the image onto the nodes, as in their machine image or with a DaemonSet. For a pod that uses a model, " +
			"ModelWarm's image warming pulls it while the node fetches the model (quickstart 12)"
	}
	mc := v.Cache
	if mc == nil {
		return why, nil, "with image warming, a node pulls the images its ModelCache lists while it fetches the model (quickstart 12)"
	}
	listed := slices.ContainsFunc(mc.Spec.Images, func(r v1alpha1.ImageRef) bool { return digest(string(r)) != "" && digest(string(r)) == digest(ref) })
	c := v.cacheCondition("Images")
	switch {
	case len(mc.Spec.Images) == 0:
		why += "; ModelCache " + mc.Name + " lists no images, so the node did not pull it ahead"
		next = v.patchCache("images", fmt.Sprintf("[%q]", cmp.Or(ref, "<image>@sha256:<digest>"))) +
			", with the operator's imageWarm.enabled (quickstart 12)"
	case c != nil && c.Status == metav1.ConditionFalse:
		evidence = append(evidence, fmt.Sprintf("ModelCache %s: Images=False %s: %s", mc.Name, c.Reason, c.Message))
		why += "; ModelCache " + mc.Name + "'s images are not pulled ahead: " + c.Message
		next = "the operator turns image warming on with the chart's imageWarm.enabled (quickstart 12)"
		if c.Reason != "Disabled" {
			next = "a node lists at most 8 images, those of the earliest caches first (quickstart 12)"
		}
	case ref != "" && !listed:
		why += fmt.Sprintf("; ModelCache %s lists other images than this container's %s", mc.Name, ref)
		if len(mc.Spec.Images) >= maxImages {
			next = fmt.Sprintf("the cache lists %d images, the most it can: put this one in the place of one it no longer needs (quickstart 12)", maxImages)
			break
		}
		// The patch replaces the list, so it names the images already there.
		var refs []string
		for _, r := range mc.Spec.Images {
			refs = append(refs, fmt.Sprintf("%q", r))
		}
		next = v.patchCache("images", "["+strings.Join(append(refs, fmt.Sprintf("%q", ref)), ",")+"]") + " (quickstart 12)"
	default:
		st := v.imageStatus(node, ref)
		if st == nil {
			why += "; unknown why the node had not pulled it ahead: its NodeCache was not read, or does not report the image"
			next = "kubectl get nodecache " + node + " -o yaml shows the node's pulls"
			break
		}
		evidence = append(evidence, fmt.Sprintf("NodeCache %s: image %s %s %s", node, st.Ref, st.Phase, st.Message))
		switch st.Phase {
		case v1alpha1.ImageFailed:
			why += "; the node's own pull of it failed: " + st.Message
			next = "the agent retries; a pull that needs a pull secret fails for good, as the node pulls with its own credentials (quickstart 12)"
		case v1alpha1.ImagePulling:
			why += "; the node was still pulling it ahead"
			next = "wait: a node that joins with the warming taint keeps pods off until its pulls end (quickstart 12)"
		default:
			why += "; unknown why: the node reports it Present, as when the pod came before the node's pull ended or the kubelet removed the image"
			next = "the kubelet's image garbage collection owns the node's images (quickstart 12)"
		}
	}
	return why, evidence, next
}

// imageRef is the container's image by digest: as the kubelet resolved it, or as the spec names it.
func (v *view) imageRef(container string) string {
	if s := v.containerStatus(container); s != nil && digest(s.ImageID) != "" {
		return strings.TrimPrefix(s.ImageID, "docker-pullable://")
	}
	if c := v.containerSpec(container); c != nil && digest(c.Image) != "" {
		return c.Image
	}
	return ""
}

func (v *view) imageStatus(node, ref string) *v1alpha1.NodeImageStatus {
	nc := v.nodeCache(node)
	if nc == nil || ref == "" {
		return nil
	}
	i := slices.IndexFunc(nc.Status.Images, func(s v1alpha1.NodeImageStatus) bool { return digest(string(s.Ref)) == digest(ref) })
	if i < 0 {
		return nil
	}
	return &nc.Status.Images[i]
}

func digest(ref string) string {
	_, d, ok := strings.Cut(ref, "@sha256:")
	if !ok {
		return ""
	}
	return d
}

// mountCause reads a FailedMount message, with the ModelWarm objects behind it. stuck says whether the pod still waits.
func (v *view) mountCause(msg string, stuck bool) (why string, evidence []string, next string) {
	node, rev := v.Pod.Spec.NodeName, v.revision
	evidence = v.cacheEvidence()
	mc := v.Cache
	switch {
	case strings.Contains(msg, "is not placed on node"):
		why = fmt.Sprintf("revision %s is not placed on node %s: placement has not given the node the model", rev, node)
		if !stuck {
			why = fmt.Sprintf("revision %s was not placed on node %s when the pod first mounted it", rev, node)
		}
		nc := v.nodeCache(node)
		if nc != nil && nc.Status.CapacityBytes > 0 {
			evidence = append(evidence, fmt.Sprintf("NodeCache %s: %s free of %s", node, gb(nc.Status.FreeBytes), gb(nc.Status.CapacityBytes)))
		}
		switch {
		case mc == nil:
			why += "; why is unknown, as the ModelCache was not read"
			next = "the ModelCache's status.nodes says which nodes were left out"
		case mc.Status.Nodes.NoRoom > 0:
			why += fmt.Sprintf("; likely no room: %d node(s) the cache selects have no room for it above the disk reserve", mc.Status.Nodes.NoRoom)
			next = "free disk on the node, lower the chart's placement.diskReservePercent (20 by default), or give the cache a " +
				"selector for nodes with room: nothing is evicted to make room (quickstart 8, A node that cannot hold both versions)"
		case nc != nil && nc.Status.CapacityBytes == 0 && len(nc.Status.Revisions) == 0:
			why += "; likely the node's agent does not run: its NodeCache has no status"
			next = "check the modelwarm-agent pod on node " + node
		case mc.Status.Nodes.Fetching >= mc.Spec.Rollout.MaxConcurrentNodes:
			why += fmt.Sprintf("; likely the wave: %d nodes fetch it, and rollout.maxConcurrentNodes is %d", mc.Status.Nodes.Fetching, mc.Spec.Rollout.MaxConcurrentNodes)
			next = "wait for the wave to reach the node, or raise rollout.maxConcurrentNodes"
		case mc.Status.Nodes.Silent > 0:
			why += fmt.Sprintf("; likely a node whose agent has not reported: %d of the cache's nodes are silent", mc.Status.Nodes.Silent)
			next = "check the modelwarm-agent pod on node " + node
		default:
			why += "; unknown why"
			next = "kubectl -n " + v.Pod.Namespace + " describe modelcache " + mc.Name
		}
	case strings.Contains(msg, "is not complete on node"), strings.Contains(msg, "DeadlineExceeded") && v.namesModelVolume(msg):
		why = fmt.Sprintf("the mount waits for node %s to fetch revision %s", node, rev)
		if !stuck {
			why = fmt.Sprintf("the mount waited for node %s to fetch revision %s", node, rev)
		}
		evidence = append(evidence, v.revEvidence(node)...)
		next = "Apply the ModelCache and wait for it to be Ready before pods use it (quickstart 8), and have new nodes join " +
			"with the warming taint, which keeps pods off until they hold the model (quickstart 13)"
		rs := v.revStatus(node)
		switch {
		case !stuck:
			next = "nothing to change if the cache was new: " + next
		case rs == nil:
			why += "; its progress is unknown: the node's NodeCache was not read, or does not list the revision"
		case rs.Phase == v1alpha1.PhaseFailed && strings.HasPrefix(rs.Message, "waiting for disk space"):
			why = fmt.Sprintf("node %s does not fetch revision %s: %s", node, rev, rs.Message)
			next = "free disk on the node: the agent fetches only above its floor, the chart's agent.diskFloorPercent of the disk"
		case rs.Phase == v1alpha1.PhaseFailed:
			why = fmt.Sprintf("the fetch of revision %s on node %s failed: %s", rev, node, rs.Message)
			next = "the agent retries with backoff; the message says what failed"
		case rs.Phase == v1alpha1.PhasePending:
			why = fmt.Sprintf("revision %s waits on node %s: %s", rev, node, rs.Message)
			next = "kubectl -n " + v.Pod.Namespace + " describe modelcache " + v.cacheName()
		case rs.Phase == v1alpha1.PhaseReady:
			why += "; the fetch has ended, and the kubelet retries the mount after a pause of up to about 2 minutes"
			next = "wait"
		default:
			next = "wait: the pod starts when the fetch ends. " + next
		}
	case strings.Contains(msg, "may not mount revision"):
		why = fmt.Sprintf("the agent refuses the mount: namespace %s may not use revision %s on node %s", v.Pod.Namespace, rev, node)
		if c := v.cacheCondition("Resolved"); c != nil && c.Status == metav1.ConditionFalse {
			evidence = append(evidence, fmt.Sprintf("ModelCache %s: Resolved=False %s: %s", mc.Name, c.Reason, c.Message))
			why += "; ModelCache " + mc.Name + " did not resolve with the namespace's token (" + c.Reason + ")"
		}
		next = "kubectl -n " + v.Pod.Namespace + " describe modelcache " + v.cacheName() + " says why the namespace may not use it (quickstart 5)"
	case strings.Contains(msg, "has not opted in to the compile cache"):
		why = "the agent refuses the compile cache volume: the namespace opted out after the pod was admitted"
		next = "delete the pod: its controller creates one without the volume (quickstart 11)"
	case strings.Contains(msg, "has no NodeCache"):
		why = "node " + node + " has no NodeCache: placement has never given it a model"
		next = "check that ModelCache " + v.cacheName() + "'s placement.nodeSelector matches the node: its status.nodes says why one was left out"
	default:
		why = "a volume did not mount"
		next = "kubectl -n " + v.Pod.Namespace + " describe pod " + v.Pod.Name
	}
	return why, evidence, next
}

// namesModelVolume reports whether a FailedMount message is about the pod's model, and not another of its volumes.
func (v *view) namesModelVolume(msg string) bool {
	vol := modelVolume(&v.Pod)
	return vol != nil && strings.Contains(msg, fmt.Sprintf("volume %q", vol.Name))
}

// modelBytes is the size of the pod's model, or 0 when it is not known.
func (v *view) modelBytes() int64 {
	if v.Cache != nil && v.Cache.Status.TotalBytes > 0 {
		return v.Cache.Status.TotalBytes
	}
	if rs := v.revStatus(v.Pod.Spec.NodeName); rs != nil && rs.Phase == v1alpha1.PhaseReady {
		return rs.Bytes
	}
	return 0
}

// warmPolicy is whether the node warms the pod's revision, and which object says so: the node's own entry, which is
// OnMount when any cache that placed it asks, or else the pod's cache. Empty when neither was read.
func (v *view) warmPolicy(node string) (v1alpha1.WarmPolicy, string) {
	if r := v.revSpec(node); r != nil && r.Warm != "" {
		return r.Warm, "NodeCache " + node
	}
	if v.Cache != nil {
		return cmp.Or(v.Cache.Spec.Warm, v1alpha1.WarmOnMount), "ModelCache " + v.Cache.Name
	}
	return "", ""
}

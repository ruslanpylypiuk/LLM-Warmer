package warm

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ruslanpylypiuk/LLM-Warmer/api/v1alpha1"
)

func image(i int) v1alpha1.ImageRef {
	return v1alpha1.ImageRef(fmt.Sprintf("registry.example.com/engine:v1@sha256:%064x", i))
}

func (e *env) puller() *Puller {
	return NewPuller(e.c, e.c, Config{NodeName: node, Namespace: namespace, Image: "registry.example/agent:v1", StoreDir: storeDir, HostStoreDir: hostDir},
		15*time.Minute)
}

func (e *env) pod(name string) *corev1.Pod {
	e.t.Helper()
	var p corev1.Pod
	if err := e.c.Get(e.t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &p); err != nil {
		e.t.Fatal(err)
	}
	return &p
}

// The pull reader has the shape the modelwarm-readers policy admits: the agent image's warm subcommand with
// PullArgs, on its own node, non-root, with one image volume pinned by digest and mounted read-only.
func TestPullReaderPodSpec(t *testing.T) {
	e := newEnv(t)
	pl := e.puller()
	if err := pl.Start(t.Context(), image(1)); err != nil {
		t.Fatal(err)
	}
	if err := pl.Start(t.Context(), image(1)); err != nil {
		t.Errorf("a second start of a running reader: %v, want none", err)
	}
	p := e.pod(PullPodName(node, image(1)))
	s := p.Spec
	// The kubelet's deadline is a minute after the agent's, so the agent sees why a pull waits.
	if s.NodeName != node || s.RestartPolicy != corev1.RestartPolicyNever || ptr.Deref(s.ActiveDeadlineSeconds, 0) != 960 {
		t.Errorf("nodeName %q, restartPolicy %q, activeDeadlineSeconds %v; want %s, Never and 960", s.NodeName, s.RestartPolicy, ptr.Deref(s.ActiveDeadlineSeconds, 0), node)
	}
	if p.Labels[LabelImage] == "" || p.Labels[LabelRevision] != "" || p.Labels["app.kubernetes.io/name"] != "modelwarm-warm" {
		t.Errorf("labels = %v, want the reader labels and %s", p.Labels, LabelImage)
	}
	if sc := s.SecurityContext; sc == nil || !ptr.Deref(sc.RunAsNonRoot, false) || ptr.Deref(sc.RunAsUser, 0) != 65532 {
		t.Errorf("securityContext = %+v, want non-root as 65532", sc)
	}
	if ptr.Deref(s.AutomountServiceAccountToken, true) {
		t.Errorf("automountServiceAccountToken unset, want false")
	}
	c := s.Containers[0]
	if len(s.Containers) != 1 || c.Image != "registry.example/agent:v1" || len(c.Command) != 0 || !slices.Equal(c.Args, PullArgs) || len(c.Env) != 0 {
		t.Errorf("containers = %+v, want one running the agent image's warm %q", s.Containers, PullArgs)
	}
	if len(c.VolumeMounts) != 1 || !c.VolumeMounts[0].ReadOnly || c.VolumeMounts[0].MountPath != "/image" || c.VolumeMounts[0].Name != "image" {
		t.Errorf("volumeMounts = %+v, want the image read-only at /image", c.VolumeMounts)
	}
	want := corev1.Volume{Name: "image", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: string(image(1)), PullPolicy: corev1.PullIfNotPresent}}}
	if len(s.Volumes) != 1 || s.Volumes[0].Image == nil || *s.Volumes[0].Image != *want.Image || s.Volumes[0].Name != want.Name {
		t.Errorf("volumes = %+v, want %+v", s.Volumes, want)
	}
}

func TestPullPodName(t *testing.T) {
	a := PullPodName(node, image(1))
	if !strings.HasPrefix(a, "mw-image-") || len(a) > 63 || a != PullPodName(node, image(1)) {
		t.Errorf("PullPodName = %q, want a stable mw-image-<hash>-<hash> of at most 63 characters", a)
	}
	// Two refs of one digest, as with and without a tag, are two images to the kubelet.
	untagged := v1alpha1.ImageRef(strings.Replace(string(image(1)), ":v1@", "@", 1))
	for _, other := range []string{PullPodName("gpu-node-2", image(1)), PullPodName(node, image(2)), PullPodName(node, untagged)} {
		if other == a {
			t.Errorf("two readers share the name %q", a)
		}
	}
}

// List shows each pull reader on the node as decide reads it, and no other pod.
func TestListShowsPullReaders(t *testing.T) {
	e := newEnv(t)
	pl := e.puller()
	e.publish("hf-on", 1)
	const n = 12
	for i := range n {
		if err := pl.Start(t.Context(), image(i)); err != nil {
			t.Fatal(err)
		}
	}
	created := e.pod(PullPodName(node, image(0))).CreationTimestamp.Time
	start := metav1.NewTime(time.Date(2026, 12, 23, 13, 55, 27, 0, time.UTC))
	statuses := [n]corev1.PodStatus{
		{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "not found"}}}}},
		{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "Completed", StartedAt: start, FinishedAt: metav1.NewTime(start.Add(time.Second))}}}}},
		{Phase: corev1.PodFailed, Reason: "DeadlineExceeded", Message: "Pod was active on the node longer than the specified deadline"},
		// The reader's own check failed, after the kubelet had started it.
		{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, StartedAt: start}}}}},
		{Phase: corev1.PodPending},
		// The kubelet's deadline passed while the pull waited: the pull's error is the message.
		{Phase: corev1.PodFailed, Reason: "DeadlineExceeded", Message: "Pod was active on the node longer than the specified deadline",
			ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "rpc error: code = NotFound"}}}}},
		{Phase: corev1.PodFailed, Message: "the node was shut down"},
		{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Running: &corev1.ContainerStateRunning{StartedAt: start}}}}},
		{Phase: corev1.PodFailed, Reason: "Evicted", Message: "low on ephemeral-storage", ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}},
		{Phase: corev1.PodFailed, Reason: "Evicted", Message: "low on ephemeral-storage", ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 137, StartedAt: start}}}}},
		// As kind's kubelet reports a container that failed to start, and one it ended while its image volume waited.
		{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "StartError", ExitCode: 128, Message: "failed to create containerd task",
				StartedAt: metav1.NewTime(time.Unix(0, 0))}}}}},
		{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "ContainerStatusUnknown", ExitCode: 137,
				Message: "The container could not be located when the pod was terminated"}}}}},
	}
	for i, st := range statuses {
		p := e.pod(PullPodName(node, image(i)))
		p.Status = st
		if err := e.c.Status().Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	got, err := pl.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b Pull) int { return strings.Compare(string(a.Ref), string(b.Ref)) })
	want := []Pull{
		{Message: "ErrImagePull: not found"},
		{StartedAt: start.Time, Ended: true},
		{Ended: true, Message: "DeadlineExceeded: Pod was active on the node longer than the specified deadline"},
		{StartedAt: start.Time, Ended: true},
		{Message: "the reader has not started"},
		{Ended: true, Message: "ErrImagePull: rpc error: code = NotFound"},
		{Ended: true, Message: "the node was shut down"},
		{StartedAt: start.Time},
		{Ended: true, Message: "Evicted: low on ephemeral-storage"},
		{StartedAt: start.Time, Ended: true},
		{Ended: true, Message: "failed to create containerd task"},
		{Ended: true, Message: "The container could not be located when the pod was terminated"},
	}
	if len(got) != len(want) {
		t.Fatalf("List = %+v, want the %d pull readers and not the weights reader", got, len(want))
	}
	for i := range want {
		w := want[i]
		w.Name, w.Ref, w.Created = PullPodName(node, image(i)), image(i), created
		g := got[i]
		g.UID = ""
		if !g.Created.Equal(w.Created) || !g.StartedAt.Equal(w.StartedAt) {
			t.Errorf("reader %d times: created %v started %v, want %v and %v", i, g.Created, g.StartedAt, w.Created, w.StartedAt)
		}
		g.Created, g.StartedAt, w.Created, w.StartedAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		if g != w {
			t.Errorf("reader %d = %+v\nwant       %+v", i, g, w)
		}
	}
}

// A pod of the reader's name that is not this node's reader of the image, as one made with a stolen token on another
// node, fails the start with what holds the name: the agent's cache would never show it.
func TestStartRefusesAnotherPodOfTheReadersName(t *testing.T) {
	for _, tc := range []struct {
		name string
		pod  func(*corev1.Pod)
		want string
	}{
		{"another node", func(p *corev1.Pod) { p.Spec.NodeName = "another-node" }, `runs on node "another-node"`},
		{"no labels", func(p *corev1.Pod) { p.Labels = nil }, "lacks the pull reader's labels"},
		{"only the image label", func(p *corev1.Pod) { p.Labels = map[string]string{LabelImage: imageHash(image(1))} }, "lacks the pull reader's labels"},
		{"another image's label", func(p *corev1.Pod) { p.Labels[LabelImage] = imageHash(image(2)) }, "lacks the pull reader's labels"},
		{"another image", func(p *corev1.Pod) { p.Spec.Volumes[0].Image.Reference = string(image(2)) }, "mounts another image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			pl := e.puller()
			squat := pl.pullPod(image(1))
			tc.pod(squat)
			if err := e.c.Create(t.Context(), squat); err != nil {
				t.Fatal(err)
			}
			err := pl.Start(t.Context(), image(1))
			want := "pod " + PullPodName(node, image(1)) + " has the reader's name, but " + tc.want
			if err == nil || err.Error() != want {
				t.Errorf("Start = %v, want %q", err, want)
			}
		})
	}
}

// The pod that holds the reader's name is read from the API server, as the agent's cache shows only readers.
func TestStartReadsThePodOfTheNameFromTheAPIServer(t *testing.T) {
	e := newEnv(t)
	cached := interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("the cache shows only readers")
		},
	})
	pl := NewPuller(cached, e.c, e.puller().cfg, 15*time.Minute)
	for range 2 {
		if err := pl.Start(t.Context(), image(1)); err != nil {
			t.Errorf("Start = %v, want none for this node's reader", err)
		}
	}
}

// Stop deletes the reader it names, and a reader that is gone counts as stopped.
func TestStopDeletesTheReader(t *testing.T) {
	e := newEnv(t)
	pl := e.puller()
	if err := pl.Start(t.Context(), image(1)); err != nil {
		t.Fatal(err)
	}
	got, err := pl.List(t.Context())
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %+v, %v; want one reader", got, err)
	}
	for range 2 {
		if err := pl.Stop(t.Context(), got[0]); err != nil {
			t.Errorf("Stop: %v", err)
		}
	}
	if left, _ := pl.List(t.Context()); len(left) != 0 {
		t.Errorf("readers after Stop = %+v, want none", left)
	}
}

// The weights Warmer leaves pull readers to the NodeCache reconciler: it neither deletes a finished one nor counts it
// as a revision's reader.
func TestWarmerIgnoresPullReaders(t *testing.T) {
	e := newEnv(t)
	if err := e.puller().Start(t.Context(), image(1)); err != nil {
		t.Fatal(err)
	}
	p := e.pod(PullPodName(node, image(1)))
	e.finish(p, corev1.PodSucceeded, corev1.ContainerStateTerminated{})
	e.reconcile(p)
	if got := e.pod(p.Name); got.UID != p.UID {
		t.Errorf("the pull reader was replaced")
	}
	if len(e.rec.Events) != 0 || e.notified.Load() != 0 {
		t.Errorf("the Warmer reported a pull reader")
	}
	readers, err := e.w.Readers()
	if err != nil || len(readers) != 0 {
		t.Errorf("Readers = %v, %v; want none", readers, err)
	}
}

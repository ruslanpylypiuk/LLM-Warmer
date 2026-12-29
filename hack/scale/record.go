package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// recorder samples what the report reads: the host every second, with the Node events and agent writes of that
// second; the controller's metrics and every container's CPU and memory every 5 s; and the API server's and etcd's
// metrics at each phase's start and end.
type recorder struct {
	out    string
	kube   kubernetes.Interface
	node   string // the kind node's container
	system string
	w      *world
	ag     *agents
	// cgroup is the kind node container's cgroup on the host, which holds the API server, etcd, KWOK and the
	// controller, but not the harness.
	cgroup string
}

var (
	controllerMetrics = []string{
		"controller_runtime_reconcile_total", "controller_runtime_reconcile_errors_total", "controller_runtime_reconcile_time_seconds",
		"workqueue_depth", "workqueue_adds_total", "workqueue_queue_duration_seconds",
		"rest_client_requests_total", "process_resident_memory_bytes", "process_cpu_seconds_total",
		"go_memstats_heap_inuse_bytes", "go_memstats_heap_alloc_bytes", "go_memstats_next_gc_bytes", "go_gc_duration_seconds_count",
		"leader_election_master_status",
	}
	apiserverMetrics = []string{
		"apiserver_request_total", "apiserver_request_duration_seconds", "apiserver_flowcontrol_rejected_requests_total",
		"apiserver_flowcontrol_request_wait_duration_seconds", "apiserver_flowcontrol_dispatched_requests_total",
		"apiserver_watch_events_total", "etcd_request_duration_seconds", "apiserver_storage_objects",
		"process_cpu_seconds_total", "process_resident_memory_bytes", "apiserver_longrunning_requests",
	}
	etcdMetrics = []string{
		"etcd_disk_wal_fsync_duration_seconds", "etcd_disk_backend_commit_duration_seconds", "etcd_mvcc_db_total_size_in_bytes",
		"etcd_server_proposals_committed_total", "process_cpu_seconds_total", "process_resident_memory_bytes",
	}
	// Histogram buckets are kept only for the resources the run is about, so a snapshot stays small.
	bucketResources = []string{`"nodes"`, `"nodecaches"`, `"modelcaches"`, `"modelrevisions"`, `"leases"`, "nodecaches.modelwarm.io", "/nodes", "/leases"}
)

// filterMetrics keeps the samples of the named metrics, and of histograms only the buckets of bucketResources and
// every _sum and _count.
func filterMetrics(text []byte, names []string, onlyResources bool) []byte {
	var b bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(text))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		i := strings.IndexAny(line, "{ ")
		if i < 0 {
			continue
		}
		name := line[:i]
		keep := false
		for _, n := range names {
			if name == n || strings.HasPrefix(name, n+"_") {
				keep = true
				break
			}
		}
		if keep && onlyResources && strings.HasSuffix(name, "_bucket") {
			keep = false
			for _, r := range bucketResources {
				if strings.Contains(line, r) {
					keep = true
					break
				}
			}
		}
		if keep {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.Bytes()
}

func (r *recorder) controllerPods(ctx context.Context) ([]corev1.Pod, error) {
	l, err := r.kube.CoreV1().Pods(r.system).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=modelwarm-controller"})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

func (r *recorder) podMetrics(ctx context.Context, pod string) ([]byte, error) {
	return r.kube.CoreV1().RESTClient().Get().AbsPath("/api/v1/namespaces", r.system, "pods", pod+":8080", "proxy", "metrics").DoRaw(ctx)
}

func (r *recorder) apiserverMetrics(ctx context.Context) ([]byte, error) {
	return r.kube.CoreV1().RESTClient().Get().AbsPath("/metrics").DoRaw(ctx)
}

func (r *recorder) etcdMetrics(ctx context.Context) ([]byte, error) {
	return exec.CommandContext(ctx, "docker", "exec", r.node, "curl", "-s", "http://127.0.0.1:2381/metrics").Output()
}

func (r *recorder) run(ctx context.Context) {
	if id, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.Id}}", r.node).Output(); err == nil {
		r.cgroup = "/sys/fs/cgroup/system.slice/docker-" + strings.TrimSpace(string(id)) + ".scope"
	} else {
		slog.Warn("kind node cgroup", "err", err)
	}
	go r.every(ctx, time.Second, r.host())
	go r.every(ctx, time.Second, r.probe(ctx))
	go r.every(ctx, 5*time.Second, r.slow())
}

func (r *recorder) every(ctx context.Context, d time.Duration, f func(context.Context, time.Time)) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			f(ctx, now)
		}
	}
}

func appendFile(path string, b []byte) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		slog.Error("record", "file", path, "err", err)
		return
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		slog.Error("record", "file", path, "err", err)
	}
}

type cpuTimes struct{ busy, iowait, total float64 }

func readCPU() cpuTimes {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return cpuTimes{}
	}
	f := strings.Fields(strings.SplitN(string(b), "\n", 2)[0])[1:]
	var v []float64
	for _, s := range f {
		x, _ := strconv.ParseFloat(s, 64)
		v = append(v, x)
	}
	var total float64
	for _, x := range v {
		total += x
	}
	// user nice system idle iowait irq softirq steal ...
	return cpuTimes{busy: total - v[3] - v[4], iowait: v[4], total: total}
}

func memAvailableMB() float64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "MemAvailable:") {
			kb, _ := strconv.ParseFloat(strings.Fields(l)[1], 64)
			return kb / 1024
		}
	}
	return 0
}

func load1() string {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return ""
	}
	return strings.Fields(string(b))[0]
}

func selfCPU() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return float64(ru.Utime.Sec+ru.Stime.Sec) + float64(ru.Utime.Usec+ru.Stime.Usec)/1e6
}

// statField reads the number after key in a cgroup or PSI file, such as usage_usec in cpu.stat or total in a
// pressure file's "some" or "full" line.
func statField(path, line, key string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || (line != "" && f[0] != line) {
			continue
		}
		for i, x := range f {
			if line == "" && x == key && i+1 < len(f) {
				v, _ := strconv.ParseFloat(f[i+1], 64)
				return v
			}
			if k, v, ok := strings.Cut(x, "="); ok && k == key {
				n, _ := strconv.ParseFloat(v, 64)
				return n
			}
		}
	}
	return 0
}

type stall struct{ kindUsage, hostSome, kindSome, kindFull float64 }

func (r *recorder) stalls() stall {
	return stall{
		kindUsage: statField(r.cgroup+"/cpu.stat", "", "usage_usec"),
		hostSome:  statField("/proc/pressure/cpu", "some", "total"),
		kindSome:  statField(r.cgroup+"/cpu.pressure", "some", "total"),
		kindFull:  statField(r.cgroup+"/cpu.pressure", "full", "total"),
	}
}

// host writes host.csv every second: the host's CPU, load and memory; the kind node's CPU, so what the host's other
// tenants use is the rest; how much of the second tasks waited for a CPU (PSI "some", on the host and in the kind
// node, and "full" in the kind node: every task of it waiting); the harness's own CPU; and the counters of Node events
// and agent requests.
func (r *recorder) host() func(context.Context, time.Time) {
	path := filepath.Join(r.out, "host.csv")
	appendFile(path, []byte("t,cpu_busy_pct,cpu_iowait_pct,load1,mem_avail_mb,harness_cpu_s,kind_cpu_cores,host_cpu_wait_pct,kind_cpu_wait_pct,kind_cpu_wait_all_pct,"+
		"node_adds,node_deletes,node_label_updates,node_taint_updates,node_other_updates,agent_writes,agent_write_errors,agent_revision_gets\n"))
	prev, prevStall, prevT := readCPU(), r.stalls(), time.Now()
	return func(_ context.Context, now time.Time) {
		cur, st := readCPU(), r.stalls()
		dt := cur.total - prev.total
		busy, iow := 0.0, 0.0
		if dt > 0 {
			busy, iow = 100*(cur.busy-prev.busy)/dt, 100*(cur.iowait-prev.iowait)/dt
		}
		wall := now.Sub(prevT).Seconds() * 1e6
		per := func(a, b float64) float64 { return (a - b) / wall }
		kind, hostWait := per(st.kindUsage, prevStall.kindUsage), 100*per(st.hostSome, prevStall.hostSome)
		kindWait, kindWaitAll := 100*per(st.kindSome, prevStall.kindSome), 100*per(st.kindFull, prevStall.kindFull)
		prev, prevStall, prevT = cur, st, now
		appendFile(path, fmt.Appendf(nil, "%.3f,%.1f,%.1f,%s,%.0f,%.2f,%.2f,%.1f,%.1f,%.1f,%d,%d,%d,%d,%d,%d,%d,%d\n", float64(now.UnixMilli())/1000, busy, iow, load1(), memAvailableMB(), selfCPU(),
			kind, hostWait, kindWait, kindWaitAll,
			r.w.nodeAdds.Load(), r.w.nodeDeletes.Load(), r.w.nodeLabels.Load(), r.w.nodeTaints.Load(), r.w.nodeOther.Load(),
			r.ag.writes.Load(), r.ag.writeErrs.Load(), r.ag.revGets.Load()))
	}
}

// probe writes probe.csv: once a second it patches one small ConfigMap and times the round trip, a write of fixed cost
// whose latency moves only with the API server's and etcd's load, so it tells a slow cluster from slow writes.
func (r *recorder) probe(ctx context.Context) func(context.Context, time.Time) {
	path := filepath.Join(r.out, "probe.csv")
	appendFile(path, []byte("t,ms,ok\n"))
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "scale-probe", Namespace: "scale-hub"}}
	if _, err := r.kube.CoreV1().ConfigMaps(cm.Namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		slog.Warn("probe", "err", err)
	}
	return func(ctx context.Context, now time.Time) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		patch := fmt.Appendf(nil, `{"data":{"t":"%d"}}`, now.UnixNano())
		start := time.Now()
		_, err := r.kube.CoreV1().ConfigMaps(cm.Namespace).Patch(ctx, cm.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		appendFile(path, fmt.Appendf(nil, "%.3f,%.1f,%d\n", float64(start.UnixMilli())/1000, float64(time.Since(start).Microseconds())/1000, btoi(err == nil)))
	}
}

// slow writes each controller pod's metrics to controller-metrics.txt and every container's CPU and memory, from the
// kind node's CRI, to containers.jsonl.
func (r *recorder) slow() func(context.Context, time.Time) {
	metricsPath, ctrPath := filepath.Join(r.out, "controller-metrics.txt"), filepath.Join(r.out, "containers.jsonl")
	return func(ctx context.Context, now time.Time) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if pods, err := r.controllerPods(ctx); err == nil {
			for _, p := range pods {
				if p.Status.Phase != corev1.PodRunning {
					continue
				}
				m, err := r.podMetrics(ctx, p.Name)
				if err != nil {
					continue
				}
				appendFile(metricsPath, append(fmt.Appendf(nil, "# t=%.3f pod=%s\n", float64(now.UnixMilli())/1000, p.Name), filterMetrics(m, controllerMetrics, false)...))
			}
		}
		out, err := exec.CommandContext(ctx, "docker", "exec", r.node, "crictl", "stats", "-o", "json").Output()
		if err != nil {
			return
		}
		var st struct {
			Stats []struct {
				Attributes struct {
					Labels map[string]string `json:"labels"`
				} `json:"attributes"`
				CPU struct {
					Usage struct {
						Value string `json:"value"`
					} `json:"usageCoreNanoSeconds"`
				} `json:"cpu"`
				Memory struct {
					WorkingSet struct {
						Value string `json:"value"`
					} `json:"workingSetBytes"`
				} `json:"memory"`
			} `json:"stats"`
		}
		if json.Unmarshal(out, &st) != nil {
			return
		}
		rows := make([][]string, 0, len(st.Stats))
		for _, s := range st.Stats {
			l := s.Attributes.Labels
			rows = append(rows, []string{l["io.kubernetes.pod.name"], l["io.kubernetes.container.name"], s.CPU.Usage.Value, s.Memory.WorkingSet.Value})
		}
		b, _ := json.Marshal(map[string]any{"t": float64(now.UnixMilli()) / 1000, "c": rows})
		appendFile(ctrPath, append(b, '\n'))
	}
}

// peaks reads each running controller container's memory.peak, the most its cgroup has used, from the kind node.
func (r *recorder) peaks(ctx context.Context) map[string]int64 {
	out, err := exec.CommandContext(ctx, "docker", "exec", r.node, "crictl", "ps", "-o", "json", "--label", "io.kubernetes.container.name=controller").Output()
	if err != nil {
		return nil
	}
	var ps struct {
		Containers []struct {
			ID     string            `json:"id"`
			Labels map[string]string `json:"labels"`
		} `json:"containers"`
	}
	if json.Unmarshal(out, &ps) != nil {
		return nil
	}
	peaks := map[string]int64{}
	for _, c := range ps.Containers {
		script := `cat "$(find /sys/fs/cgroup -type d -name "*` + c.ID + `*" | head -1)/memory.peak"`
		b, err := exec.CommandContext(ctx, "docker", "exec", r.node, "sh", "-c", script).Output()
		if err != nil {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err == nil {
			peaks[c.Labels["io.kubernetes.pod.name"]] = v
		}
	}
	return peaks
}

// snap saves the API server's, etcd's and the controller pods' metrics as they are now, under snaps/<label>-*.txt.
func (r *recorder) snap(ctx context.Context, label string) {
	dir := filepath.Join(r.out, "snaps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Error("snap", "err", err)
		return
	}
	header := fmt.Appendf(nil, "# t=%.3f\n", float64(time.Now().UnixMilli())/1000)
	if m, err := r.apiserverMetrics(ctx); err == nil {
		appendFile(filepath.Join(dir, label+"-apiserver.txt"), append(header, filterMetrics(m, apiserverMetrics, true)...))
	} else {
		slog.Warn("snap apiserver", "err", err)
	}
	if m, err := r.etcdMetrics(ctx); err == nil {
		appendFile(filepath.Join(dir, label+"-etcd.txt"), append(header, filterMetrics(m, etcdMetrics, false)...))
	} else {
		slog.Warn("snap etcd", "err", err)
	}
	if pods, err := r.controllerPods(ctx); err == nil {
		for _, p := range pods {
			if m, err := r.podMetrics(ctx, p.Name); err == nil {
				appendFile(filepath.Join(dir, label+"-controller-"+p.Name+".txt"), append(header, filterMetrics(m, controllerMetrics, false)...))
			}
		}
	}
}

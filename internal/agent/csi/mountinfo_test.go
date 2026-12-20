package csi

import (
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/ruslanpylypiuk/LLM-Warmer/internal/manifest"
)

const (
	storeDir = "/var/lib/modelwarm"
	podsDir  = "/var/lib/kubelet/pods"
	recorded = "hf-a77369b4fff58a82"
)

// testdata/mountinfo is the agent's /proc/self/mountinfo on a k3s node with two pods mounting one revision, trimmed to
// the store, the kubelet's pods dir, and mounts under it that are not the store's.
func readFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func parse(t *testing.T, s string) mountTable {
	t.Helper()
	tab, err := parseMountInfo([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func TestInUseFromRecordedMountInfo(t *testing.T) {
	fixture := readFixture(t)
	tab := parse(t, fixture)
	if len(tab) != 10 {
		t.Fatalf("parsed %d entries, want 10", len(tab))
	}
	want := map[manifest.RevisionName]int32{revName(t, recorded): 2}
	if got := tab.inUse(storeDir, podsDir); !maps.Equal(got, want) {
		t.Errorf("inUse = %v, want %v", got, want)
	}
	target := podsDir + "/08259729-b64f-4ac5-bb70-21836be0f739/volumes/kubernetes.io~csi/model/mount"
	if e, ok := tab.at(target); !ok || !e.readOnly || e.root != storeDir+"/revisions/"+recorded {
		t.Errorf("at(target) = %+v, %v", e, ok)
	}

	// A second volume of the same revision in one pod is still one pod.
	var second string
	for _, l := range strings.Split(fixture, "\n") {
		if strings.HasPrefix(l, "1124 ") {
			second = strings.Replace(strings.Replace(l, "1124 ", "1400 ", 1), "/model/mount", "/model-2/mount", 1)
		}
	}
	if got := parse(t, fixture+second+"\n").inUse(storeDir, podsDir); !maps.Equal(got, want) {
		t.Errorf("inUse with two volumes in one pod = %v, want %v", got, want)
	}

	// A store that is not mounted where the agent looks holds no published revisions.
	if got := tab.inUse("/mnt/nvme/modelwarm", podsDir); len(got) != 0 {
		t.Errorf("inUse of another store = %v, want none", got)
	}
}

// On the GPU nodes the store is on its own NVMe filesystem, so a bind's root is relative to that filesystem.
func TestInUseStoreOnItsOwnFilesystem(t *testing.T) {
	tab := parse(t, `28 1 259:1 / / rw,relatime shared:1 - ext4 /dev/root rw
1305 1291 259:3 /modelwarm /var/lib/modelwarm rw,relatime shared:761 - xfs /dev/nvme1n1 rw
1306 1291 259:1 /var/lib/kubelet/pods /var/lib/kubelet/pods rw,relatime shared:1 - ext4 /dev/root rw
1237 1306 259:3 /modelwarm/revisions/hf-x /var/lib/kubelet/pods/u1/volumes/kubernetes.io~csi/m/mount ro,nosuid,nodev,relatime shared:761 - xfs /dev/nvme1n1 rw
1238 1306 259:1 /modelwarm/revisions/hf-y /var/lib/kubelet/pods/u2/volumes/kubernetes.io~csi/m/mount ro,relatime shared:1 - ext4 /dev/root rw
`)
	want := map[manifest.RevisionName]int32{revName(t, "hf-x"): 1}
	if got := tab.inUse(storeDir, podsDir); !maps.Equal(got, want) {
		t.Errorf("inUse = %v, want %v (hf-y is on another filesystem)", got, want)
	}
}

func TestParseMountInfoUnescapesPaths(t *testing.T) {
	tab := parse(t, `40 28 259:1 /a\040b /mnt/with\011tab\134x rw - ext4 /dev/root rw
`)
	if tab[0].root != "/a b" || tab[0].mountPoint != "/mnt/with\ttab\\x" {
		t.Errorf("unescaped = %q %q", tab[0].root, tab[0].mountPoint)
	}
	for _, bad := range []string{"40 28 259:1 / /mnt\\04 rw - ext4 /dev/root rw", "40 28 259:1 / /mnt rw"} {
		if _, err := parseMountInfo([]byte(bad)); err == nil {
			t.Errorf("parseMountInfo(%q) succeeded", bad)
		}
	}
}

// A compile cache volume is the root of a filesystem on a loop device. A model volume is a bind of a directory, even
// when the store itself is on a loop device.
func TestCompileVolumeFromMountInfo(t *testing.T) {
	tab := parse(t, `1305 1291 7:3 /modelwarm /var/lib/modelwarm rw,relatime shared:761 - ext4 /dev/loop3 rw
1310 1306 7:5 / /var/lib/kubelet/pods/u1/volumes/kubernetes.io~csi/modelwarm-compile-cache/mount rw,nosuid,nodev,relatime shared:770 master:3 - ext4 /dev/loop5 rw
1311 1306 7:3 /modelwarm/revisions/hf-x /var/lib/kubelet/pods/u1/volumes/kubernetes.io~csi/m/mount ro,nosuid,nodev,relatime - ext4 /dev/loop3 rw
1312 1306 0:54 / /var/lib/kubelet/pods/u1/volumes/kubernetes.io~projected/token rw,relatime shared:452 - tmpfs tmpfs rw
`)
	for i, want := range []bool{false, true, false, false} {
		if got := tab[i].isCompileVolume(); got != want {
			t.Errorf("%s: isCompileVolume = %v, want %v", tab[i].mountPoint, got, want)
		}
	}
	if tab[1].source != "/dev/loop5" {
		t.Errorf("source = %q, want /dev/loop5", tab[1].source)
	}
	if _, err := parseMountInfo([]byte("40 28 259:1 / /mnt rw shared:1 master:2 x y ext4\n")); err == nil {
		t.Error("parseMountInfo succeeded on a line with no separator")
	}
}

func revName(t *testing.T, s string) manifest.RevisionName {
	t.Helper()
	r, err := manifest.ParseRevisionName(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

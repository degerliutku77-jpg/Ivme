package hw

import (
	"runtime"
	"testing"
)

func TestDrivesListsSystemDisk(t *testing.T) {
	ds := Drives()
	if len(ds) == 0 {
		t.Fatal("no drives found")
	}
	for _, d := range ds {
		if d.Total == 0 || d.Free > d.Total {
			t.Fatalf("bad sizes: %+v", d)
		}
	}
	t.Logf("%+v", ds)
}

func TestDriveOfPrefersLongestMount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mount points are Unix paths")
	}
	ds := []Drive{{Path: "/"}, {Path: "/media/me/disk"}, {Path: "/media/me/disk2"}}
	if d, _ := DriveOf(ds, "/media/me/disk/Ivme"); d.Path != "/media/me/disk" {
		t.Fatalf("got %s", d.Path)
	}
	if d, _ := DriveOf(ds, "/media/me/disk2"); d.Path != "/media/me/disk2" {
		t.Fatalf("got %s", d.Path)
	}
	if d, _ := DriveOf(ds, "/home/me"); d.Path != "/" {
		t.Fatalf("got %s", d.Path)
	}
}

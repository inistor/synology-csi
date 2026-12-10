package service

import (
	"errors"
	"fmt"
	"testing"

	"github.com/inistor/synology-csi/pkg/dsm/webapi"
)

func count(calls []string, name string) int {
	n := 0
	for _, c := range calls {
		if c == name {
			n++
		}
	}
	return n
}

// Every volume lookup lists the iSCSI volumes, so a LunGet per mapped LUN made
// each CSI call cost a request per volume on the DSM.
func TestListingCostsOneLunListWhateverTheNumberOfVolumes(t *testing.T) {
	f := newFakeIscsi()
	for i := 2; i <= 50; i++ {
		uuid := fmt.Sprintf("uuid-%d", i)
		f.luns[uuid] = webapi.LunInfo{Uuid: uuid, Name: fmt.Sprintf("k8s-csi-pvc-%d", i)}
		f.targets[100+i] = webapi.TargetInfo{TargetId: 100 + i, MappedLuns: []webapi.MappedLun{{LunUuid: uuid}}}
	}

	infos, err := listDsmISCSIVolumes(f, "dsm")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 50 {
		t.Errorf("listed %d volumes, want 50", len(infos))
	}
	if n := count(f.calls, "LunList"); n != 1 {
		t.Errorf("LunList called %d times, want 1", n)
	}
	if n := count(f.calls, "LunGet"); n != 0 {
		t.Errorf("LunGet called %d times for LUNs the list already returned, want 0", n)
	}
}

// A mapped LUN the list leaves out still exists; reading its absence from the
// list as "deleted" would report a live volume gone.
func TestAMappedLunMissingFromTheListIsLookedUpOnItsOwn(t *testing.T) {
	f := newFakeIscsi()
	f.unlisted = map[string]bool{"uuid-1": true}

	infos, err := listDsmISCSIVolumes(f, "dsm")
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].VolumeId != "uuid-1" {
		t.Errorf("listed %v, want uuid-1", infos)
	}
	if n := count(f.calls, "LunGet"); n != 1 {
		t.Errorf("LunGet called %d times, want 1 for the unlisted LUN", n)
	}
}

// Without the LUN list nothing can be said about any volume.
func TestAFailedLunListLeavesTheListingIncomplete(t *testing.T) {
	f := newFakeIscsi()
	f.failLunList = errors.New("connection refused")

	if _, err := listDsmISCSIVolumes(f, "dsm"); err == nil {
		t.Error("a failed LUN list must leave the listing incomplete")
	}
}

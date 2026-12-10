// Copyright 2021 Synology Inc.

package driver

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/inistor/synology-csi/pkg/dsm/webapi"
	"github.com/inistor/synology-csi/pkg/models"
)

// A logout that fails leaves the session logged in. Reporting the unstage as
// done would let kubelet forget the volume and the attachment move to another
// node while this one can still write to the LUN.
func TestUnstageFailsWhenTheLogoutFails(t *testing.T) {
	// The device lookup sees no session, so it doesn't wait for a device
	// that will never appear; the logout's own check then sees the session.
	e := &recordingExecutor{sessionOutputs: []string{""}, sessionOutput: sessionLine(testIqn), fail: "--logout"}
	ns := &nodeServer{Initiator: newTestInitiator(e), tools: NewTools(e)}
	volume := &models.K8sVolumeRespSpec{
		DsmIp:  "1.2.3.4",
		Target: webapi.TargetInfo{Iqn: testIqn, MappedLuns: []webapi.MappedLun{{MappingIndex: 1}}},
	}

	err := ns.logoutTarget(volume)

	if status.Code(err) != codes.Internal {
		t.Fatalf("logoutTarget with a failed logout = %v, want Internal", err)
	}
}

// The node record is what a retried unstage logs out with, so a failed logout
// must leave it in place.
func TestFailedLogoutKeepsTheNodeRecord(t *testing.T) {
	e := &recordingExecutor{sessionOutput: sessionLine(testIqn), fail: "--logout"}

	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err == nil {
		t.Fatal("logout succeeded although iscsiadm --logout failed")
	}
	if i := e.find("-o delete"); i >= 0 {
		t.Errorf("deleted the node record after a failed logout: %q", e.ran[i])
	}
}

// A session can end between the listing and the logout. iscsiadm then exits
// 21 (no matching session) or 2 (the session ended during the logout); the
// target is logged out either way, and the record still goes.
func TestLogoutOfASessionThatJustEndedSucceeds(t *testing.T) {
	for _, exit := range []int{iscsiErrNoObjsFound, iscsiErrSessNotFound} {
		e := &recordingExecutor{sessionOutput: sessionLine(testIqn), fail: "--logout", failStatus: exit}

		if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err != nil {
			t.Errorf("exit %d: logout = %v, want success", exit, err)
		}
		if e.find("-o delete") < 0 {
			t.Errorf("exit %d: expected the node record to be removed, ran: %v", exit, e.ran)
		}
	}
}

// A session listing that fails says nothing about the session. Read as "no
// session", it skipped the logout and reported the unstage done, leaving the
// session logged in with nothing to retry it.
func TestUnstageFailsWhenTheSessionsCannotBeListed(t *testing.T) {
	e := &recordingExecutor{fail: "-m session"}
	ns := &nodeServer{Initiator: newTestInitiator(e), tools: NewTools(e)}
	volume := &models.K8sVolumeRespSpec{
		DsmIp:  "1.2.3.4",
		Target: webapi.TargetInfo{Iqn: testIqn, MappedLuns: []webapi.MappedLun{{MappingIndex: 1}}},
	}

	err := ns.logoutTarget(volume)

	if status.Code(err) != codes.Internal {
		t.Fatalf("logoutTarget with a failed session listing = %v, want Internal", err)
	}
	if i := e.find("-o delete"); i >= 0 {
		t.Errorf("deleted the node record without knowing the session was gone: %q", e.ran[i])
	}
}

// The logout itself refuses too, for any caller, and keeps the record.
func TestLogoutFailsWhenTheSessionsCannotBeListed(t *testing.T) {
	e := &recordingExecutor{fail: "-m session"}

	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err == nil {
		t.Fatal("logout succeeded without knowing whether the session exists")
	}
	if i := e.find("-o delete"); i >= 0 {
		t.Errorf("deleted the node record without knowing the session was gone: %q", e.ran[i])
	}
}

// "No sessions at all" is iscsiadm's exit 21, an answer and not a failure.
func TestNoSessionsAtAllIsNotAFailure(t *testing.T) {
	e := &recordingExecutor{fail: "-m session", failStatus: iscsiErrNoObjsFound}

	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err != nil {
		t.Fatalf("logout with no sessions logged in = %v, want success", err)
	}
	if e.find("-o delete") < 0 {
		t.Errorf("expected the node record to be removed, ran: %v", e.ran)
	}
}

// Copyright 2021 Synology Inc.

package driver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	utilexec "k8s.io/utils/exec"
	testingexec "k8s.io/utils/exec/testing"
)

// recordingExecutor captures the commands the driver runs so a teardown can be
// checked for what it did and in which order.
type recordingExecutor struct {
	ran []string
	// fail makes any command whose joined form contains this substring return
	// an error.
	fail string
	// failStatus, when set, makes that failure an exit with this status.
	failStatus int
	// sessionOutput is what `iscsiadm -m session` reports.
	sessionOutput string
	// sessionOutputs, while not used up, answers the session listings in
	// order before sessionOutput does.
	sessionOutputs []string
}

func (e *recordingExecutor) Command(cmd string, args ...string) utilexec.Cmd {
	line := strings.TrimSpace(cmd + " " + strings.Join(args, " "))
	e.ran = append(e.ran, line)

	out := ""
	if cmd == "iscsiadm" && len(args) >= 2 && args[0] == "-m" && args[1] == "session" {
		out = e.sessionOutput
		if len(e.sessionOutputs) > 0 {
			out, e.sessionOutputs = e.sessionOutputs[0], e.sessionOutputs[1:]
		}
	}

	action := func() ([]byte, []byte, error) {
		if e.fail != "" && strings.Contains(line, e.fail) {
			if e.failStatus != 0 {
				return []byte("boom"), nil, testingexec.FakeExitError{Status: e.failStatus}
			}
			return []byte("boom"), nil, fmt.Errorf("command failed")
		}
		return []byte(out), nil, nil
	}
	// The session list is read with Output(), everything else with
	// CombinedOutput(), so answer either.
	fake := &testingexec.FakeCmd{
		CombinedOutputScript: []testingexec.FakeAction{action},
		OutputScript:         []testingexec.FakeAction{action},
	}
	return fake
}

func (e *recordingExecutor) CommandContext(_ context.Context, cmd string, args ...string) utilexec.Cmd {
	return e.Command(cmd, args...)
}

func (e *recordingExecutor) find(substr string) int {
	for i, line := range e.ran {
		if strings.Contains(line, substr) {
			return i
		}
	}
	return -1
}

const (
	testIqn    = "iqn.2000-01.com.synology:test.target"
	testPortal = "1.2.3.4:3260"
)

func sessionLine(iqn string) string {
	return "tcp: [1] " + testPortal + ",1 " + iqn + " (non-flash)"
}

func newTestInitiator(e *recordingExecutor) *initiatorDriver {
	return &initiatorDriver{tools: NewTools(e)}
}

// The record outliving the session is the reported failure mode (#138): iscsid
// keeps trying to log in to a target DSM has already deleted.
func TestLogoutRemovesTheNodeRecord(t *testing.T) {
	e := &recordingExecutor{sessionOutput: sessionLine(testIqn)}
	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	logout := e.find("--logout")
	del := e.find("-o delete")
	if logout < 0 {
		t.Fatalf("expected a logout, ran: %v", e.ran)
	}
	if del < 0 {
		t.Fatalf("expected the node record to be deleted, ran: %v", e.ran)
	}
	if del < logout {
		t.Errorf("expected the record to be removed after the logout, ran: %v", e.ran)
	}
}

// The case that actually strands a record is the one where the session is
// already gone, so an early return on "no session" would skip the cleanup
// exactly when it matters.
func TestNodeRecordIsRemovedEvenWithNoSession(t *testing.T) {
	e := &recordingExecutor{sessionOutput: ""} // no sessions at all
	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if e.find("-o delete") < 0 {
		t.Errorf("expected the stale node record to be removed with no session present, ran: %v", e.ran)
	}
	if e.find("--logout") >= 0 {
		t.Errorf("did not expect a logout when there is no session, ran: %v", e.ran)
	}
}

// Detaching succeeded; a leftover record is noise, not a failure to report.
func TestLogoutSucceedsWhenTheRecordCannotBeRemoved(t *testing.T) {
	e := &recordingExecutor{sessionOutput: sessionLine(testIqn), fail: "-o delete"}
	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err != nil {
		t.Errorf("a record that could not be removed should not fail the unstage, got %v", err)
	}
}

func TestFlushReportsFailure(t *testing.T) {
	tools := NewTools(&recordingExecutor{})

	if err := tools.flushDeviceBuffers("/dev/no-such-device"); err == nil {
		t.Error("expected an error when the flush fails; silently continuing to logout " +
			"is what loses the writes still held in memory")
	}
}

// DSM advertises each target on several portals and discovery records every
// one, so deleting by portal left the others, and the target's directory under
// /etc/iscsi/nodes, behind for every volume.
func TestNodeRecordsAreRemovedForEveryPortal(t *testing.T) {
	e := &recordingExecutor{sessionOutput: sessionLine(testIqn)}
	if err := newTestInitiator(e).logout(testIqn, "1.2.3.4"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	i := e.find("-o delete")
	if i < 0 {
		t.Fatalf("expected the node records to be deleted, ran: %v", e.ran)
	}
	if strings.Contains(e.ran[i], "--portal") {
		t.Errorf("delete is limited to one portal: %q", e.ran[i])
	}
}

// Discovery recorded every target the DSM serves on every attach; only the
// target being attached may be recorded, and before the login.
func TestLoginRecordsOnlyItsOwnTarget(t *testing.T) {
	e := &recordingExecutor{}
	if err := newTestInitiator(e).login(testIqn, testPortal); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if i := e.find("discovery"); i >= 0 {
		t.Errorf("ran a discovery, which records every target the DSM serves: %q", e.ran[i])
	}
	record := e.find("--op new")
	login := e.find("--login")
	if record < 0 || login < 0 || record > login {
		t.Fatalf("expected the target to be recorded, then logged in to; ran: %v", e.ran)
	}
	if !strings.Contains(e.ran[record], testIqn) || !strings.Contains(e.ran[record], testPortal) {
		t.Errorf("record is not for the target being attached: %q", e.ran[record])
	}
}

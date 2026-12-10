package driver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inistor/synology-csi/pkg/utils/hostexec"
)

// hungIscsiadm returns tools whose iscsiadm never returns, as when iscsid
// stops answering its socket.
func hungIscsiadm(t *testing.T) tools {
	t.Helper()
	script := filepath.Join(t.TempDir(), "iscsiadm")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	executor, err := hostexec.New(map[string]string{"iscsiadm": script}, "")
	if err != nil {
		t.Fatal(err)
	}
	hung := NewTools(executor)
	hung.commandTimeout = 100 * time.Millisecond
	return hung
}

// An iscsiadm that hangs is stopped, so a stage or an unstage fails and the
// kubelet calls again, where it would otherwise hold the call forever.
func TestAHungIscsiadmIsStopped(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(tools) error
	}{
		{"new node", func(t tools) error { return t.iscsiadm_new_node(testIqn, testPortal) }},
		{"login", func(t tools) error { return t.iscsiadm_login(testIqn, testPortal) }},
		{"logout", func(t tools) error { return t.iscsiadm_logout(testIqn) }},
		{"delete node", func(t tools) error { return t.iscsiadm_delete_node(testIqn) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			hung := hungIscsiadm(t)
			started := time.Now()

			err := c.run(hung)

			if err == nil {
				t.Error("a hung iscsiadm reported success")
			}
			if elapsed := time.Since(started); elapsed > 10*time.Second {
				t.Errorf("the hung iscsiadm ran for %v", elapsed)
			}
		})
	}
}

// The session listing is stopped too, and reports that it failed: read as
// "no sessions", it would let an unstage skip the logout and report success.
func TestAHungSessionListingIsStopped(t *testing.T) {
	hung := hungIscsiadm(t)
	started := time.Now()

	if _, err := hung.iscsiadm_session(); err == nil {
		t.Error("a hung listing reported success")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Errorf("the hung listing ran for %v", elapsed)
	}
}

// A killed iscsiadm leaves its login running in iscsid, so a retried stage
// finds the session without node.startup set to manual. It sets it then.
func TestLoginToAnExistingSessionSetsManualStartup(t *testing.T) {
	e := &recordingExecutor{sessionOutput: sessionLine(testIqn)}

	if err := newTestInitiator(e).login(testIqn, testPortal); err != nil {
		t.Fatal(err)
	}

	if i := e.find("node.startup"); i < 0 || !strings.Contains(e.ran[i], "manual") {
		t.Errorf("expected node.startup set to manual, ran: %v", e.ran)
	}
	if i := e.find("--login"); i >= 0 {
		t.Errorf("logged in again to an existing session: %q", e.ran[i])
	}
}

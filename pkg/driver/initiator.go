/*
Copyright 2021 Synology Inc.

Copyright 2017 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/inistor/synology-csi/pkg/utils/hostexec"
	log "github.com/sirupsen/logrus"
	utilexec "k8s.io/utils/exec"
)

type initiatorDriver struct {
	chapUser     string
	chapPassword string
	tools        tools
}

type iscsiSession struct {
	Protocol string
	Id       int32
	Portal   string
	Iqn      string
	Name     string
}

const (
	ISCSIPort = 3260
)

// iscsiadm's exit statuses, from open-iscsi's iscsi_err.h.
const (
	// iscsiErrSessNotFound is ISCSI_ERR_SESS_NOT_FOUND: the session ended
	// while iscsiadm worked on it, as when it ends during a logout.
	iscsiErrSessNotFound = 2
	// iscsiErrNoObjsFound is ISCSI_ERR_NO_OBJS_FOUND: no session or record
	// matches, such as a logout of a target with no session.
	iscsiErrNoObjsFound = 21
)

// isExitStatus reports whether err is a host command's exit with status.
func isExitStatus(err error, status int) bool {
	var exitErr utilexec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitStatus() == status
}

type tools struct {
	executor hostexec.Executor
	// ISCSIReplacementTimeout, in seconds, goes into the record of every target
	// logged in to. Zero leaves the record with the node's own default.
	ISCSIReplacementTimeout int
	// commandTimeout replaces iscsiadmTimeout when it is set.
	commandTimeout time.Duration
}

// iscsiadmTimeout stops an iscsiadm that iscsid never answers, so a stage or
// an unstage fails and the kubelet calls again instead of waiting on it
// forever. It is longer than a login to an unreachable portal takes to give up
// under open-iscsi's default retries (8 x 15s), so it cuts short no login that
// could still succeed.
//
// Killing iscsiadm can't leave its record database locked: iscsiadm holds that
// lock only while it reads or writes a record file, never while it waits on
// iscsid, which is where it hangs.
const iscsiadmTimeout = 3 * time.Minute

// NewTools creates a new tools wrapper for calling utilities with given executor
func NewTools(executor hostexec.Executor) tools {
	return tools{
		executor: executor,
	}
}

func (t *tools) iscsiadm(cmdArgs ...string) utilexec.Cmd {
	timeout := iscsiadmTimeout
	if t.commandTimeout != 0 {
		timeout = t.commandTimeout
	}
	// The caller runs the command after this returns, so the timer, not a
	// deferred cancel, ends the context.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(timeout, cancel)
	return t.executor.CommandContext(ctx, "iscsiadm", cmdArgs...)
}

// parseSession takes the raw stdout from the `iscsiadm -m session` command and encodes it into an iSCSI session type
func parseSessions(lines string) []iscsiSession {
	entries := strings.Split(strings.TrimSpace(lines), "\n")
	r := strings.NewReplacer("[", "",
		"]", "")

	var sessions []iscsiSession
	for _, entry := range entries {
		e := strings.Fields(entry)
		if len(e) < 4 || !strings.HasSuffix(e[0], ":") {
			continue
		}
		// iscsiadm diagnostics ("iscsiadm: could not ...") also have four fields
		// and a colon-terminated first field; the bracketed session id is what
		// tells a real session line apart from one.
		id64, err := strconv.ParseInt(r.Replace(e[1]), 10, 32)
		if err != nil {
			continue
		}

		var name string
		if iqn := strings.SplitN(e[3], ":", 2); len(iqn) == 2 {
			name = iqn[1]
		}

		s := iscsiSession{
			Protocol: strings.Split(e[0], ":")[0],
			Id:       int32(id64),
			Portal:   strings.Split(e[2], ",")[0],
			Iqn:      e[3],
			Name:     name,
		}
		sessions = append(sessions, s)
	}

	return sessions
}

// commandStderr recovers the stderr captured by Output(), which CombinedOutput()
// would otherwise have folded into the returned bytes.
func commandStderr(err error) string {
	var exitErr *utilexec.ExitErrorWrapper
	if errors.As(err, &exitErr) {
		return strings.TrimSpace(string(exitErr.Stderr))
	}
	return ""
}

// iscsiadm_session lists the host's iSCSI sessions. An error means the listing
// failed, or timed out, so nothing can be said about any session: callers must
// not read it as "no sessions", or a logout is skipped while the session stays.
func (t *tools) iscsiadm_session() ([]iscsiSession, error) {
	cmd := t.iscsiadm("-m", "session")
	// Output() rather than CombinedOutput(): iscsiadm diagnostics go to stderr
	// and must never reach parseSessions.
	out, err := cmd.Output()
	if err != nil {
		if isExitStatus(err, iscsiErrNoObjsFound) { // `-m session` with no sessions logged in
			log.Info("No active iscsi session found.")
			return nil, nil
		}
		log.Errorf("Failed to run iscsiadm session: %v: %s", err, commandStderr(err))
		return nil, fmt.Errorf("failed to list iSCSI sessions: %w", err)
	}

	return parseSessions(string(out)), nil
}

// iscsiadm_new_node records the one target and portal the driver is about to
// log in to. SendTargets discovery would record every target the DSM serves,
// on every portal it advertises, on each attach; those records belong to no
// volume on this node, so nothing ever removed them. Creating a record that
// already exists replaces it, so this is safe to repeat.
func (t *tools) iscsiadm_new_node(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--op", "new")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_login(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--login")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_update_node_replacement_timeout(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--op", "update",
		"--name", "node.session.timeo.replacement_timeout",
		"--value", strconv.Itoa(t.ISCSIReplacementTimeout))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_update_node_startup(iqn, portal string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--portal", portal,
		"--op", "update",
		"--name", "node.startup",
		"--value", "manual")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s (%v)", string(out), err)
	}
	return nil
}

func (t *tools) iscsiadm_logout(iqn string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"--logout")
	if _, err := cmd.CombinedOutput(); err != nil {
		// The session was listed a moment ago, but may have ended since: it
		// is gone either way, which is what a logout is for.
		if isExitStatus(err, iscsiErrNoObjsFound) || isExitStatus(err, iscsiErrSessNotFound) {
			log.Infof("Session[%s] had already ended at logout.", iqn)
			return nil
		}
		return err
	}
	return nil
}

// iscsiadm_delete_node removes the node records for a target. A record is
// separate from the session: logging out ends the session but leaves the record
// behind, and iscsid then retries the login every 60 seconds against a target
// DSM has already deleted. Reported in #138, where a node kept doing that
// across reboots until the record was removed by hand.
//
// Discovery records the target once per portal the DSM advertises (each of its
// addresses, IPv6 too), so the records are removed for every portal, not only
// the one the driver logged in through.
func (t *tools) iscsiadm_delete_node(iqn string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"-o", "delete")
	if _, err := cmd.CombinedOutput(); err != nil {
		return err
	}
	return nil
}

func (t *tools) iscsiadm_rescan(iqn string) error {
	cmd := t.iscsiadm(
		"-m", "node",
		"--targetname", iqn,
		"-R")
	if _, err := cmd.CombinedOutput(); err != nil {
		return err
	}
	return nil
}

func (t *tools) hasSession(targetIqn string, portal string) (bool, error) {
	sessions, err := t.iscsiadm_session()
	if err != nil {
		return false, err
	}

	for _, s := range sessions {
		if targetIqn == s.Iqn && (portal == s.Portal || portal == "") {
			return true, nil
		}
	}

	return false, nil
}

func (t *tools) listSessionsByIqn(targetIqn string) (matchedSessions []iscsiSession, err error) {
	sessions, err := t.iscsiadm_session()
	if err != nil {
		return nil, err
	}

	for _, s := range sessions {
		if targetIqn == s.Iqn {
			matchedSessions = append(matchedSessions, s)
		}
	}

	return matchedSessions, nil
}

func (d *initiatorDriver) login(targetIqn string, portal string) error {
	exists, err := d.tools.hasSession(targetIqn, portal)
	if err != nil {
		return err
	}
	if exists {
		log.Infof("Session[%s] already exists.", targetIqn)
		// A killed iscsiadm leaves its login running in iscsid, so the
		// session can exist without the update below having run. Setting
		// the startup again is harmless, and without it a host whose
		// default is automatic logs in at boot before the kubelet asks.
		d.setManualStartup(targetIqn, portal)
		return nil
	}

	if err := d.tools.iscsiadm_new_node(targetIqn, portal); err != nil {
		log.Errorf("Failed to record target [%s] portal [%s]: %v", targetIqn, portal, err)
		return err
	}

	// The session takes its replacement timeout from the record at login, so
	// setting it any later leaves the session on the old value. Logging in
	// anyway would leave the volume less tolerant of a path outage than asked
	// for, with nothing to show for it.
	if d.tools.ISCSIReplacementTimeout > 0 {
		if err := d.tools.iscsiadm_update_node_replacement_timeout(targetIqn, portal); err != nil {
			log.Errorf("Failed to set replacement timeout %ds on target [%s] portal [%s]: %v",
				d.tools.ISCSIReplacementTimeout, targetIqn, portal, err)
			return err
		}
	}

	if err := d.tools.iscsiadm_login(targetIqn, portal); err != nil {
		log.Errorf("Failed in login of the target: %v", err)
		return err
	}

	d.setManualStartup(targetIqn, portal)

	log.Infof("Login target portal [%s], iqn [%s].", portal, targetIqn)

	return nil
}

// setManualStartup keeps iscsid from logging in to the target at boot, so
// only a stage logs the node in.
func (d *initiatorDriver) setManualStartup(targetIqn, portal string) {
	if err := d.tools.iscsiadm_update_node_startup(targetIqn, portal); err != nil {
		log.Warnf("Failed to update target node.startup to manual: %v", err)
	}
}

func (d *initiatorDriver) logout(targetIqn string, ip string) error {
	portal := fmt.Sprintf("%s:%d", ip, ISCSIPort)

	exists, err := d.tools.hasSession(targetIqn, "")
	if err != nil {
		// Unknown is not "no session": skipping the logout and reporting it
		// done would leave the session behind with nothing to retry it.
		return err
	}
	if exists {
		if err := d.tools.iscsiadm_logout(targetIqn); err != nil {
			log.Errorf("Failed in logout of the target.\nTarget [%s], Portal [%s], Err[%v]",
				targetIqn, portal, err)
			return err
		}
		log.Infof("Logout target portal [%s], iqn [%s].", portal, targetIqn)
	} else {
		log.Infof("Session[%s] doesn't exist.", targetIqn)
	}

	// Deliberately outside the session check: the case that leaves iscsid
	// retrying forever is exactly the one where the session is already gone but
	// the record is not, so returning early on "no session" would skip the
	// cleanup precisely when it is needed.
	if err := d.tools.iscsiadm_delete_node(targetIqn); err != nil {
		// Not fatal. The volume is detached either way; what is left behind is
		// a record that makes noise rather than one that breaks anything.
		log.Warnf("Failed to remove the iSCSI node records for target [%s], "+
			"iscsid may keep retrying the login: %v", targetIqn, err)
	}

	return nil
}

func (d *initiatorDriver) rescan(targetIqn string) error {
	exists, err := d.tools.hasSession(targetIqn, "")
	if err != nil {
		return err
	}
	if !exists {
		msg := fmt.Sprintf("Session[%s] doesn't exist.", targetIqn)
		log.Error(msg)
		return errors.New(msg)
	}

	if err := d.tools.iscsiadm_rescan(targetIqn); err != nil {
		log.Errorf("Failed in rescan of the target.\nTarget [%s], Err[%v]",
			targetIqn, err)
		return err
	}

	log.Infof("Rescan target iqn [%s].", targetIqn)

	return nil
}

// fsyncDevice opens a block device and fsyncs it, which makes the kernel
// write back its dirty pages and then send a SYNCHRONIZE CACHE to the target
// (the LUNs advertise write-back caching, so the flush is not elided).
//
// It exists because BLKFLSBUF alone is not enough: the DSM's iSCSI backstore
// acknowledges writes into the DSM's own page cache and never fsyncs them, so
// after the pre-logout flush the data exists only in the DSM's memory. Taking
// a snapshot or clone of the LUN in that state can lose the data from the
// source LUN while the copy keeps it -- measured directly: a 1MiB write left
// the backing file at 0 allocated blocks until this fsync, which brought it
// to 2048. CSI unstage always precedes the snapshot and clone operations
// Kubernetes tests do, so syncing here closes that window.
func (t *tools) fsyncDevice(devPath string) error {
	f, err := os.OpenFile(devPath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

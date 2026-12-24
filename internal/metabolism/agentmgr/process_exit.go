package agentmgr

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// agentBootTimeout bounds how long a boot waits for the child's UDS socket when
// no execution.agents.agent_boot_timeout_ms is configured
// (InstanceManager.SetAgentBootTimeout). One value for both boot paths (it was a
// const duplicated in bootAgent and bootDaemonAgent, free to drift); a var so a
// test can shorten it.
var agentBootTimeout = 10 * time.Second

// processExit is the ONE Wait a child process gets. done closes when the child
// has exited and err holds Wait's result; a closed channel can be received from
// any number of times, so the boot path and the ADR-0033 crash watcher can both
// observe the same exit without racing for cmd.Wait (which may only be called
// once per process).
type processExit struct {
	done chan struct{}
	err  error
	// cmd is the child, so a graceful shutdown can kill one that is still
	// booting (not yet a tracked instance) and wait for its cleanup; agentID
	// names it when that wait times out (ENG-2095). Both are set before the
	// Wait goroutine starts and never written again.
	cmd     *exec.Cmd
	agentID string
	// limitKill is why the sandbox killed the child over a resource limit
	// ("" if it did not; ENG-2112). Set before done closes, never after.
	limitKill string
}

// watchExit starts the child's Wait goroutine and registers it under instanceID.
func (im *InstanceManager) watchExit(agentID, instanceID string, cmd *exec.Cmd) *processExit {
	return im.watchExitThen(agentID, instanceID, cmd, nil)
}

// watchExitThen is watchExit with a cleanup that runs after Wait returns and
// BEFORE done closes, so an observer of the exit also sees it cleaned up. A
// sandboxed agent's cleanup releases its sandbox (job object / cgroup /
// container) and removes its scratch and socket directories (ADR-0157 D1.2:
// deleted at exit). The goroutine is the one Wait goroutine every child
// already has; nothing new is owned.
//
// The child is also registered in im.children until that goroutine has
// finished — cleanup included — and it is the goroutine itself that removes
// it, before done closes (CAMBR-DF286). A teardown path drops the instance from im.exits, so im.children is
// what a graceful shutdown waits on: an instance's out/ is in the ledger
// before KillAllAgents returns and the ledger pool closes (ENG-2095).
func (im *InstanceManager) watchExitThen(agentID, instanceID string, cmd *exec.Cmd, after func()) *processExit {
	pe := &processExit{done: make(chan struct{}), cmd: cmd, agentID: agentID}
	im.mu.Lock()
	im.exits[instanceID] = pe
	im.children[instanceID] = pe
	im.mu.Unlock()
	go func() {
		pe.err = cmd.Wait()
		// ADR-0157 D4.2/D4.4: the token lives exactly as long as the process.
		// Every exit (crash, kill, normal return) revokes it here, before any
		// observer of the exit (the crash watcher's restart) mints a new one.
		im.tokens.Revoke(instanceID)
		if after != nil {
			after()
		}
		// Untrack the child BEFORE done closes: KillAllAgents returns once every
		// done is closed, and a child still in im.children then is a stopped
		// agent the manager still lists. Closing first let a shutdown return
		// in between (CAMBR-DF286, GitHub run 51472646191). Nobody waits on
		// done while holding im.mu (exitedLocked only polls it), so taking the
		// lock here first cannot deadlock.
		im.mu.Lock()
		pe.limitKill = im.limitKills[instanceID]
		delete(im.limitKills, instanceID)
		if im.children[instanceID] == pe {
			delete(im.children, instanceID)
		}
		im.mu.Unlock()
		close(pe.done)
	}()
	return pe
}

// noteLimitKill records why the sandbox killed an instance over a resource
// limit (ENG-2112). The sandboxed cleanup calls it; the instance's Wait
// goroutine moves it onto its processExit, under im.mu, before the exit is
// observable, so the map holds an entry only for that short window.
func (im *InstanceManager) noteLimitKill(instanceID, reason string) {
	im.mu.Lock()
	defer im.mu.Unlock()
	if im.limitKills == nil {
		im.limitKills = map[string]string{}
	}
	im.limitKills[instanceID] = reason
}

// limitKillOf is why the sandbox killed an exited instance over a resource
// limit ("" if it did not, or the exit is no longer tracked). Read it after
// the exit channel closed.
func (im *InstanceManager) limitKillOf(instanceID string) string {
	im.mu.Lock()
	defer im.mu.Unlock()
	if pe := im.exits[instanceID]; pe != nil {
		return pe.limitKill
	}
	return ""
}

// forgetExit drops the registration after a failed boot (the goroutine itself
// ends when the killed child is reaped).
func (im *InstanceManager) forgetExit(instanceID string) {
	im.mu.Lock()
	delete(im.exits, instanceID)
	im.mu.Unlock()
}

// awaitExit returns a channel that closes when the child registered under
// instanceID has exited. An instance that was booted without watchExit (a test
// DaemonBootHook that only placed a cmd) gets a watcher started now, which is
// the pre-2026-11-01 behaviour of the crash watcher calling Wait itself.
func (im *InstanceManager) awaitExit(instanceID string, cmd *exec.Cmd) <-chan struct{} {
	im.mu.Lock()
	pe, ok := im.exits[instanceID]
	agentID := ""
	if inst := im.instances[instanceID]; inst != nil {
		agentID = inst.AgentID
	}
	im.mu.Unlock()
	if ok {
		return pe.done
	}
	return im.watchExit(agentID, instanceID, cmd).done
}

// awaitSocket waits for the agent's UDS socket to appear, giving up on timeout,
// on ctx, or on the child exiting first. timeout <= 0 means agentBootTimeout.
//
// A child that dies at import time (missing dependency, bad entrypoint, unknown
// flag) used to be reported only after the full timeout, as "socket did not
// appear", which hid the real cause — its stderr had gone to forwardPipe seconds
// earlier — and made every step routed to such an agent pay the whole timeout
// before dispatch fell back
// (T-20261031-bootagent-waits-the-full-10-s-boottimeout-even).
func awaitSocket(ctx context.Context, cmd *exec.Cmd, exit *processExit, socketPath, who string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = agentBootTimeout
	}
	const pollInterval = 50 * time.Millisecond
	exited := func() error {
		return fmt.Errorf("%s: process exited before opening socket %s: %s (its stderr was forwarded to the log)",
			who, socketPath, exitStatus(exit.err))
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, statErr := os.Stat(socketPath); statErr == nil {
			return nil
		}
		select {
		case <-exit.done:
			return exited()
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			return fmt.Errorf("%s: socket %s did not appear within %s", who, socketPath, timeout)
		}
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return ctx.Err()
		case <-exit.done:
			return exited()
		case <-time.After(pollInterval):
		}
	}
}

func exitStatus(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

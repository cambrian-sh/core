package agentmgr

import (
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
)

// exitOrderRounds is how many child exits the ordering test watches; each
// round is one real child process.
const exitOrderRounds = 5

// exitOrderCheckers is how many goroutines queue for im.mu behind the Wait
// goroutine in each round.
const exitOrderCheckers = 20

// TestProcessExit_UntrackedBeforeExitIsObservable: a child's exit is never
// observable (done closed) while the child is still in im.children. Kernel
// shutdown (KillAllAgents) returns as soon as every done channel is closed, so
// a child still listed then is a stopped agent the manager still tracks
// (CAMBR-DF286; "1 children still tracked after the wait" in GitHub run
// 51472646191).
//
// Left alone, the Wait goroutine nearly always untracks the child right after
// it closes done, so the test fixes the order in which goroutines get im.mu.
// The test holds im.mu while the Wait goroutine and then the checkers queue
// for it. It releases and at once retakes the lock, so the woken Wait
// goroutine loses once after waiting more than 1 ms: that puts sync.Mutex in
// starvation mode, where the lock passes from waiter to waiter in queue order
// and a running goroutine cannot take it back. Every Wait-goroutine section
// under im.mu is then followed by a checker's. A checker that finds the child
// listed watches done while it holds the lock: done must not close.
func TestProcessExit_UntrackedBeforeExitIsObservable(t *testing.T) {
	if testing.Short() {
		t.Skip("launches real subprocesses; skipped in -short")
	}
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	im := NewInstanceManager("127.0.0.1:1")
	const id = "inst-order"
	late := 0
	for i := 0; i < exitOrderRounds; i++ {
		reaped := make(chan struct{})
		cmd := startLingeringChild(t)
		pe := im.watchExitThen("a", id, cmd, func() { close(reaped) })

		im.mu.Lock()
		_ = cmd.Process.Kill() // the child is ours; its Wait goroutine reaps it
		<-reaped
		time.Sleep(3 * time.Millisecond) // the Wait goroutine queues for im.mu
		var wg sync.WaitGroup
		var mu sync.Mutex
		sawExitWhileListed := false
		for c := 0; c < exitOrderCheckers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				im.mu.Lock()
				defer im.mu.Unlock()
				if _, listed := im.children[id]; !listed {
					return
				}
				select {
				case <-pe.done:
					mu.Lock()
					sawExitWhileListed = true
					mu.Unlock()
				case <-time.After(time.Millisecond):
				}
			}()
		}
		time.Sleep(3 * time.Millisecond) // the checkers queue behind it
		im.mu.Unlock()
		im.mu.Lock() // the woken Wait goroutine loses once: starvation mode
		time.Sleep(2 * time.Millisecond)
		im.mu.Unlock()
		wg.Wait()
		<-pe.done
		for childrenLeft(im) != 0 { // let a late untrack land before the id is reused
			time.Sleep(time.Millisecond)
		}
		if sawExitWhileListed {
			late++
		}
	}
	if late > 0 {
		t.Fatalf("in %d of %d exits, done closed while the child was still tracked", late, exitOrderRounds)
	}
}

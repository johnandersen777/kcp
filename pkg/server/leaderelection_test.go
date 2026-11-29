/*
Copyright 2026 The kcp Authors.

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

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/tools/leaderelection"
)

// TestLeaderElectionTiming holds the constants to client-go's rule: RunOrDie panics on a
// configuration that breaks it, and only when the election starts.
func TestLeaderElectionTiming(t *testing.T) {
	if leaderElectionLeaseDuration <= leaderElectionRenewDeadline {
		t.Errorf("lease duration %s must be greater than the renew deadline %s", leaderElectionLeaseDuration, leaderElectionRenewDeadline)
	}
	if jittered := time.Duration(leaderelection.JitterFactor * float64(leaderElectionRetryPeriod)); leaderElectionRenewDeadline <= jittered {
		t.Errorf("renew deadline %s must be greater than the retry period times the jitter factor, %s", leaderElectionRenewDeadline, jittered)
	}
}

// oldLeaderCallbacksEnv, when set, runs these tests on the callback bodies from before
// startLeading (no lock, the term's context not looked at). The tests of a lost term, a late
// callback and a half-built set then fail, and the race detector reports the map; only
// TestLeaderInstallsAgainAfterStartedSet passes on both. It shows what the tests catch:
//
//	KCP_TEST_OLD_LEADER_CALLBACKS=1 go test -run 'TestLeader|TestStartLeading' ./pkg/server/
const oldLeaderCallbacksEnv = "KCP_TEST_OLD_LEADER_CALLBACKS"

// leaderCallbacks are the bodies of OnStartedLeading and OnStoppedLeading.
type leaderCallbacks struct {
	started func(leaderElectionCtx context.Context, install func() error) error
	stopped func()
}

func leaderCallbacksUnderTest(s *Server) leaderCallbacks {
	if os.Getenv(oldLeaderCallbacksEnv) == "" {
		return leaderCallbacks{started: s.startLeading, stopped: s.uninstallControllers}
	}
	return leaderCallbacks{
		started: func(leaderElectionCtx context.Context, install func() error) error {
			if len(s.controllers) == 0 {
				if err := install(); err != nil {
					return err
				}
			}
			s.startControllers(leaderElectionCtx)
			return nil
		},
		stopped: func() {
			for key := range s.controllers {
				delete(s.controllers, key)
			}
		},
	}
}

// fakeController stands in for a controller built by an install function. Like a real one it
// can run once: its Start shuts its queue down on return.
type fakeController struct {
	name    string
	install int

	lock          sync.Mutex
	starts        int
	startedOnDone bool
	running       bool
	shutDown      bool
}

func (c *fakeController) start(ctx context.Context) {
	c.lock.Lock()
	c.starts++
	if ctx.Err() != nil {
		c.startedOnDone = true
	}
	c.running = true
	c.lock.Unlock()

	defer func() {
		c.lock.Lock()
		c.running = false
		c.shutDown = true // defer queue.ShutDown()
		c.lock.Unlock()
	}()
	<-ctx.Done()
}

// leaderTerms drives the two leader election callbacks the way client-go's LeaderElector.Run
// does: OnStartedLeading in a goroutine nothing waits for, and at the end of the term the
// context cancelled first, then OnStoppedLeading called in line.
type leaderTerms struct {
	t         *testing.T
	s         *Server
	callbacks leaderCallbacks
	names     []string
	stepCh    chan struct{} // one tick per controller registered by a slow install; nil for a fast one

	lock     sync.Mutex
	installs int
	built    []*fakeController
	term     int
	cancels  map[int]context.CancelFunc
	done     sync.WaitGroup
}

func newLeaderTerms(t *testing.T, controllers int) *leaderTerms {
	t.Helper()
	s := &Server{controllers: make(map[string]*controllerWrapper)}
	l := &leaderTerms{
		t:         t,
		s:         s,
		callbacks: leaderCallbacksUnderTest(s),
		cancels:   make(map[int]context.CancelFunc),
	}
	for i := range controllers {
		l.names = append(l.names, fmt.Sprintf("controller-%02d", i))
	}
	t.Cleanup(func() {
		l.lock.Lock()
		defer l.lock.Unlock()
		for _, cancel := range l.cancels {
			cancel()
		}
	})
	return l
}

// install builds and registers one set, as installControllers does, and returns its number.
func (l *leaderTerms) install() error {
	l.lock.Lock()
	l.installs++
	install := l.installs
	l.lock.Unlock()

	for _, name := range l.names {
		c := &fakeController{name: name, install: install}
		l.lock.Lock()
		l.built = append(l.built, c)
		l.lock.Unlock()
		if err := l.s.registerController(&controllerWrapper{
			Name:   name,
			Wait:   func(context.Context, *Server) error { return nil },
			Runner: c.start,
		}); err != nil {
			return err
		}
		if l.stepCh != nil {
			l.stepCh <- struct{}{}
			time.Sleep(2 * time.Millisecond) // a slow host
		}
	}
	return nil
}

func (l *leaderTerms) startTerm() int {
	l.lock.Lock()
	l.term++
	term := l.term
	ctx, cancel := context.WithCancel(context.Background())
	l.cancels[term] = cancel
	l.lock.Unlock()

	l.done.Add(1)
	go func() {
		defer l.done.Done()
		if err := l.callbacks.started(ctx, l.install); err != nil {
			l.t.Errorf("term %d: %v", term, err)
		}
	}()
	return term
}

func (l *leaderTerms) stopTerm(term int) {
	l.lock.Lock()
	cancel := l.cancels[term]
	l.lock.Unlock()
	cancel()
	l.callbacks.stopped()
}

func (l *leaderTerms) installCount() int {
	l.lock.Lock()
	defer l.lock.Unlock()
	return l.installs
}

// problems lists what is wrong when the set of the given install should be the one running:
// each of its controllers running, started once on a live context and not shut down, and no
// controller of any install started twice or on a done context.
func (l *leaderTerms) problems(install int) []string {
	l.lock.Lock()
	defer l.lock.Unlock()

	var problems []string
	running := map[string]int{}
	for _, c := range l.built {
		c.lock.Lock()
		if c.startedOnDone {
			problems = append(problems, fmt.Sprintf("%s of install %d was started on a done context", c.name, c.install))
		}
		if c.starts > 1 {
			problems = append(problems, fmt.Sprintf("%s of install %d was started %d times", c.name, c.install, c.starts))
		}
		if c.running {
			if c.install != install {
				problems = append(problems, fmt.Sprintf("%s of install %d runs, want only install %d", c.name, c.install, install))
			}
			running[c.name]++
		}
		if c.install == install && c.shutDown {
			problems = append(problems, fmt.Sprintf("%s of install %d was shut down", c.name, c.install))
		}
		c.lock.Unlock()
	}
	for _, name := range l.names {
		if running[name] != 1 {
			problems = append(problems, fmt.Sprintf("%s runs %d times, want 1", name, running[name]))
		}
	}
	return problems
}

// waitRunning waits until the set of the given install is the one running (see problems).
func (l *leaderTerms) waitRunning(install int) {
	l.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		problems := l.problems(install)
		if len(problems) == 0 {
			return
		}
		if time.Now().After(deadline) {
			for _, p := range problems {
				l.t.Error(p)
			}
			l.t.FailNow()
		}
		time.Sleep(time.Millisecond)
	}
}

func (l *leaderTerms) registered() map[string]*controllerWrapper {
	l.s.controllersLock.Lock()
	defer l.s.controllersLock.Unlock()
	registered := make(map[string]*controllerWrapper, len(l.s.controllers))
	for name, c := range l.s.controllers {
		registered[name] = c
	}
	return registered
}

// TestLeaderReentryKeepsControllers is the sequence that left a kcp leading with no
// controllers: leadership lost a second time while the callback of the second term was still
// installing, then won again at once. The set that install built is kept, and the third term
// starts it with no install of its own.
func TestLeaderReentryKeepsControllers(t *testing.T) {
	l := newLeaderTerms(t, 40)

	// Server.Run installs once before any term; the first term starts that set.
	if err := l.install(); err != nil {
		t.Fatal(err)
	}
	first := l.startTerm()
	l.done.Wait()
	l.waitRunning(1)
	l.stopTerm(first)

	// The second term installs slowly and is lost with 15 of 40 controllers registered.
	l.stepCh = make(chan struct{})
	second := l.startTerm()
	for range 15 {
		<-l.stepCh
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.stopTerm(second)
	}()
	go func() {
		// the install goes on at its own pace
		for range l.stepCh {
		}
	}()
	<-stopped

	// The third term is won as soon as the second is over.
	l.startTerm()
	l.done.Wait()
	close(l.stepCh)

	l.waitRunning(2)
	if got := l.installCount(); got != 2 {
		t.Errorf("%d installs, want 2: one before any term, one by the second term, none by the third", got)
	}
	if got := len(l.registered()); got != len(l.names) {
		t.Errorf("%d controllers registered in the last term, want %d", got, len(l.names))
	}
}

// TestLeaderInstallsAgainAfterStartedSet: a set a term has started is dropped at the end of
// the term, and the next term installs and starts a new one.
func TestLeaderInstallsAgainAfterStartedSet(t *testing.T) {
	l := newLeaderTerms(t, 5)
	if err := l.install(); err != nil {
		t.Fatal(err)
	}
	for install := 1; install <= 3; install++ {
		term := l.startTerm()
		l.done.Wait()
		l.waitRunning(install)
		l.stopTerm(term)
		if got := len(l.registered()); got != 0 {
			t.Fatalf("%d controllers registered after term %d ended, want 0", got, term)
		}
	}
	if got := l.installCount(); got != 3 {
		t.Errorf("%d installs, want 3", got)
	}
}

// TestStartLeadingAfterTermEnded: a callback that only begins once its term is over (and maybe
// the next term already runs) touches nothing.
func TestStartLeadingAfterTermEnded(t *testing.T) {
	l := newLeaderTerms(t, 5)
	if err := l.install(); err != nil {
		t.Fatal(err)
	}
	l.startTerm()
	l.done.Wait()
	l.waitRunning(1)
	before := l.registered()

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.callbacks.started(ended, l.install); err != nil {
		t.Fatal(err)
	}

	// Runners the late callback started, if any, have had their turn before this passes.
	time.Sleep(50 * time.Millisecond)
	l.waitRunning(1)
	if got := l.installCount(); got != 1 {
		t.Errorf("%d installs, want 1: the late callback must not install", got)
	}
	after := l.registered()
	if len(after) != len(before) {
		t.Fatalf("%d controllers registered after the late callback, want %d", len(after), len(before))
	}
	for name, c := range before {
		if after[name] != c {
			t.Errorf("%s was registered again by the late callback", name)
		}
	}
}

// TestStartLeadingNeverKeepsHalfBuiltSet: an install that fails or panics part way leaves no
// set registered, so no later term starts part of one.
func TestStartLeadingNeverKeepsHalfBuiltSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func()
	}{
		{name: "error", fail: func() {}},
		{name: "panic", fail: func() { panic("install") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLeaderTerms(t, 5)
			failed := errors.New("install failed")
			install := func() error {
				for _, name := range l.names[:3] {
					if err := l.s.registerController(&controllerWrapper{
						Name:   name,
						Wait:   func(context.Context, *Server) error { return nil },
						Runner: func(context.Context) { t.Errorf("%s of a half-built set was started", name) },
					}); err != nil {
						return err
					}
				}
				tc.fail()
				return failed
			}

			func() {
				defer func() { _ = recover() }()
				if err := l.callbacks.started(context.Background(), install); !errors.Is(err, failed) {
					t.Errorf("got error %v, want %v", err, failed)
				}
			}()
			if got := len(l.registered()); got != 0 {
				t.Fatalf("%d controllers of a half-built set stay registered, want 0", got)
			}

			// The next term installs a complete set and starts it.
			l.startTerm()
			l.done.Wait()
			l.waitRunning(1)
		})
	}
}

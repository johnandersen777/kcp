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
	"fmt"
	"sync"
	"testing"
	"time"
)

// fakeController stands in for a controller built by an install function. Like a real one it
// can run once: its Start shuts its queue down on return.
type fakeController struct {
	name string
	term int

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
	t      *testing.T
	s      *Server
	names  []string
	stepCh chan int // one tick per controller registered by a slow install; nil for a fast one

	lock    sync.Mutex
	term    int
	built   []*fakeController
	cancels map[int]context.CancelFunc
	done    sync.WaitGroup
}

func (l *leaderTerms) install(term int) error {
	for _, name := range l.names {
		c := &fakeController{name: name, term: term}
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
			l.stepCh <- term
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
		if err := l.s.startLeading(ctx, func() error { return l.install(term) }); err != nil {
			l.t.Errorf("term %d: %v", term, err)
		}
	}()
	return term
}

// waitRunning waits until every controller built by the install of the given term runs.
func (l *leaderTerms) waitRunning(installTerm int) {
	l.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		running, built := 0, 0
		l.lock.Lock()
		for _, c := range l.built {
			if c.term != installTerm {
				continue
			}
			built++
			c.lock.Lock()
			if c.running {
				running++
			}
			c.lock.Unlock()
		}
		l.lock.Unlock()
		if running == built {
			return
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%d of the %d controllers of install %d run", running, built, installTerm)
		}
		time.Sleep(time.Millisecond)
	}
}

func (l *leaderTerms) stopTerm(term int) {
	l.lock.Lock()
	cancel := l.cancels[term]
	l.lock.Unlock()
	cancel()
	l.s.uninstallControllers()
}

// TestLeaderReentryKeepsControllers is the sequence that left a kcp leading with no
// controllers: leadership lost a second time while the callback of the second term was still
// installing, then won again at once.
func TestLeaderReentryKeepsControllers(t *testing.T) {
	names := make([]string, 0, 40)
	for i := range 40 {
		names = append(names, fmt.Sprintf("controller-%02d", i))
	}
	l := &leaderTerms{
		t:       t,
		s:       &Server{controllers: make(map[string]*controllerWrapper)},
		names:   names,
		cancels: make(map[int]context.CancelFunc),
	}

	// Server.Run installs once before any term; the first term starts that set.
	if err := l.install(0); err != nil {
		t.Fatal(err)
	}
	first := l.startTerm()
	l.done.Wait()
	l.waitRunning(0)
	l.stopTerm(first)

	// The second term installs slowly and is lost with 15 of 40 controllers registered.
	l.stepCh = make(chan int)
	second := l.startTerm()
	for range 15 {
		<-l.stepCh
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.stopTerm(second)
	}()

	// The third term is won while the second term's callback still runs.
	go func() {
		// the installs go on at their own pace
		for range l.stepCh {
		}
	}()
	<-stopped
	third := l.startTerm()
	l.done.Wait()
	close(l.stepCh)

	// Every controller of the last term runs, once, and nothing else does.
	deadline := time.Now().Add(10 * time.Second)
	for {
		problems := l.check(third)
		if len(problems) == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, p := range problems {
				t.Error(p)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	l.s.controllersLock.Lock()
	registered := len(l.s.controllers)
	l.s.controllersLock.Unlock()
	if registered != len(names) {
		t.Errorf("%d controllers registered in the last term, want %d", registered, len(names))
	}

	l.stopTerm(third)
}

func (l *leaderTerms) check(last int) []string {
	l.lock.Lock()
	defer l.lock.Unlock()

	var problems []string
	running := map[string]int{}
	for _, c := range l.built {
		c.lock.Lock()
		if c.startedOnDone {
			problems = append(problems, fmt.Sprintf("%s of term %d was started on a done context", c.name, c.term))
		}
		if c.starts > 1 {
			problems = append(problems, fmt.Sprintf("%s of term %d was started %d times", c.name, c.term, c.starts))
		}
		if c.running {
			if c.term != last {
				problems = append(problems, fmt.Sprintf("%s of term %d still runs in term %d", c.name, c.term, last))
			}
			running[c.name]++
		}
		if c.term == last && c.shutDown {
			problems = append(problems, fmt.Sprintf("%s of term %d was shut down", c.name, c.term))
		}
		c.lock.Unlock()
	}
	for _, name := range l.names {
		if running[name] != 1 {
			problems = append(problems, fmt.Sprintf("%s runs %d times in term %d, want 1", name, running[name], last))
		}
	}
	return problems
}

// Copyright (c) 2026 Jonas Kaninda.
//
// This file is part of Miabi.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/miabi-io/runner/proto"
)

// gatedExecutor logs "line <n>" each time release receives, and ends the step when release closes.
type gatedExecutor struct {
	release  chan struct{}
	canceled chan struct{}
}

func newGated() *gatedExecutor {
	return &gatedExecutor{release: make(chan struct{}), canceled: make(chan struct{})}
}

func (g *gatedExecutor) Begin(context.Context, proto.JobSpec, func(string)) (JobRun, error) {
	return g, nil
}
func (g *gatedExecutor) Close() {}
func (g *gatedExecutor) Step(ctx context.Context, _ proto.StepSpec, log func(string)) (StepResult, error) {
	for n := 1; ; n++ {
		select {
		case _, ok := <-g.release:
			if !ok {
				return StepResult{}, nil
			}
			log(fmt.Sprintf("line %d", n))
		case <-ctx.Done():
			close(g.canceled)
			return StepResult{}, ctx.Err()
		}
	}
}

func testHost(t *testing.T, exec Executor) *jobHost {
	t.Helper()
	h := newJobHost(exec)
	t.Cleanup(h.stopAll)
	return h
}

type cpConn struct {
	conn net.Conn
	dec  *json.Decoder
}

func open(t *testing.T, host *jobHost, spec proto.JobSpec) *cpConn {
	t.Helper()
	cp, rn := net.Pipe()
	go func() {
		_ = host.serve(context.Background(), rn)
		_ = rn.Close()
	}()
	if err := proto.WriteJob(cp, spec); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	return &cpConn{conn: cp, dec: json.NewDecoder(cp)}
}

func (c *cpConn) next(t *testing.T) proto.Frame {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var f proto.Frame
	if err := c.dec.Decode(&f); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return f
}

func (c *cpConn) nextLog(t *testing.T) proto.Frame {
	t.Helper()
	for {
		if f := c.next(t); f.Type == proto.FrameLog {
			return f
		}
	}
}

func keyed(key string) proto.JobSpec {
	return proto.JobSpec{JobKey: key, Steps: []proto.StepSpec{{Ordinal: 0, Name: "tick"}}}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestResumableJobSurvivesDroppedStream(t *testing.T) {
	g := newGated()
	host := testHost(t, g)
	first := open(t, host, keyed("pipeline:1"))
	g.release <- struct{}{}
	seen := first.nextLog(t)
	_ = first.conn.Close()

	g.release <- struct{}{}
	g.release <- struct{}{}
	close(g.release)

	second := open(t, host, proto.JobSpec{JobKey: "pipeline:1", Resume: &proto.Resume{After: seen.Seq}})
	var lines []string
	for {
		f := second.next(t)
		if f.Seq != 0 && f.Seq <= seen.Seq {
			t.Fatalf("replayed frame %d at or before the resume point %d", f.Seq, seen.Seq)
		}
		if f.Type == proto.FrameLog {
			lines = append(lines, f.Line)
		}
		if f.Type == proto.FrameDone {
			if f.Status != statusSucceeded {
				t.Fatalf("done = %s, want succeeded", f.Status)
			}
			break
		}
	}
	if fmt.Sprint(lines) != "[line 2 line 3]" {
		t.Fatalf("lines after resume = %v, want [line 2 line 3]", lines)
	}
}

func TestLegacyJobStopsWhenStreamCloses(t *testing.T) {
	g := newGated()
	c := open(t, testHost(t, g), proto.JobSpec{Steps: []proto.StepSpec{{Ordinal: 0, Name: "tick"}}})
	g.release <- struct{}{}
	c.nextLog(t)
	_ = c.conn.Close()
	waitClosed(t, g.canceled, "the job to be cancelled")
}

func TestControlCancelStopsResumableJob(t *testing.T) {
	g := newGated()
	c := open(t, testHost(t, g), keyed("pipeline:2"))
	g.release <- struct{}{}
	c.nextLog(t)
	if err := proto.WriteControl(c.conn, proto.Control{Cancel: true}); err != nil {
		t.Fatalf("write cancel: %v", err)
	}
	waitClosed(t, g.canceled, "the job to be cancelled")
	for {
		if f := c.next(t); f.Type == proto.FrameDone {
			if f.Status != statusFailed {
				t.Fatalf("done = %s, want failed", f.Status)
			}
			return
		}
	}
}

func TestResumeUnknownJobFails(t *testing.T) {
	c := open(t, testHost(t, newGated()), proto.JobSpec{JobKey: "pipeline:9", Resume: &proto.Resume{}})
	if f := c.next(t); f.Type != proto.FrameError {
		t.Fatalf("first frame = %+v, want an error", f)
	}
	if f := c.next(t); f.Type != proto.FrameDone || f.Status != statusFailed {
		t.Fatalf("second frame = %+v, want done/failed", f)
	}
}

func TestReapCancelsAbandonedJob(t *testing.T) {
	g := newGated()
	host := testHost(t, g)
	c := open(t, host, keyed("pipeline:3"))
	g.release <- struct{}{}
	c.nextLog(t)
	_ = c.conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		host.mu.Lock()
		job := host.jobs["pipeline:3"]
		host.mu.Unlock()
		job.mu.Lock()
		detached := job.attached == 0
		job.mu.Unlock()
		if detached {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stream never detached")
		}
		time.Sleep(10 * time.Millisecond)
	}

	host.reap(time.Now().Add(detachTimeout / 2))
	select {
	case <-g.canceled:
		t.Fatal("cancelled before the detach timeout")
	case <-time.After(50 * time.Millisecond):
	}
	host.reap(time.Now().Add(detachTimeout + time.Second))
	waitClosed(t, g.canceled, "the abandoned job to be cancelled")
}

func TestJournalReportsTrimmedFrames(t *testing.T) {
	j := newJournal()
	for i := 0; i < journalCap+10; i++ {
		j.add(proto.Frame{Type: proto.FrameLog})
	}
	out, lost, _, _ := j.after(0)
	if lost != 10 || len(out) != journalCap || out[0].Seq != 11 {
		t.Fatalf("lost=%d len=%d first=%d, want 10, %d, 11", lost, len(out), out[0].Seq, journalCap)
	}
}

func TestRedispatchReplacesTheOldAttempt(t *testing.T) {
	old := newGated()
	host := testHost(t, old)
	first := open(t, host, keyed("pipeline:4"))
	old.release <- struct{}{}
	first.nextLog(t)
	_ = first.conn.Close()

	host.exec = fakeExecutor{results: map[int]StepResult{0: {}}}
	second := open(t, host, keyed("pipeline:4"))
	waitClosed(t, old.canceled, "the old attempt to be cancelled")
	for {
		if f := second.next(t); f.Type == proto.FrameDone {
			if f.Status != statusSucceeded {
				t.Fatalf("done = %s, want succeeded", f.Status)
			}
			return
		}
	}
}

func TestRedactMasksLinesBeforeTheyAreBuffered(t *testing.T) {
	exec := fakeExecutor{results: map[int]StepResult{0: {}}, logs: map[int]string{0: "token=s3cret ok"}}
	c := open(t, testHost(t, exec), proto.JobSpec{JobKey: "pipeline:5", Redact: []string{"s3cret"}, Steps: []proto.StepSpec{{Ordinal: 0}}})
	if f := c.nextLog(t); f.Line != "token=•••• ok" {
		t.Fatalf("line = %q, want the secret masked", f.Line)
	}
}

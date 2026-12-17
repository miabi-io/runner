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
	"io"
	"strings"
	"sync"
	"time"

	"github.com/jkaninda/logger"
	"github.com/miabi-io/runner/proto"
)

const (
	// A frame window, not a byte budget: a reattach after a longer outage gets a "lines lost" note instead.
	journalCap = 20000
	// Long enough to ride out a control plane or gateway restart, short enough to free a runner nobody will reclaim.
	detachTimeout = 5 * time.Minute
	// A finished job stays so a control plane that reattaches late still receives its final frames.
	finishedRetention = 5 * time.Minute
	reapInterval      = 30 * time.Second
)

type journal struct {
	mu      sync.Mutex
	frames  []proto.Frame
	next    int64
	closed  bool
	changed chan struct{}
}

func newJournal() *journal { return &journal{next: 1, changed: make(chan struct{})} }

func (j *journal) add(f proto.Frame) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return
	}
	f.Seq = j.next
	j.next++
	j.frames = append(j.frames, f)
	if len(j.frames) > 2*journalCap {
		j.frames = append([]proto.Frame(nil), j.frames[len(j.frames)-journalCap:]...)
	}
	j.notify()
}

func (j *journal) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.closed = true
	j.notify()
}

func (j *journal) notify() {
	close(j.changed)
	j.changed = make(chan struct{})
}

// after returns every retained frame past seq, how many were trimmed before them, and whether the job has ended.
func (j *journal) after(seq int64) (out []proto.Frame, lost int64, finished bool, changed <-chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	window := j.frames
	if len(window) > journalCap {
		window = window[len(window)-journalCap:]
	}
	if len(window) > 0 && window[0].Seq > seq+1 {
		lost = window[0].Seq - seq - 1
		seq = window[0].Seq - 1
	}
	for _, f := range window {
		if f.Seq > seq {
			out = append(out, f)
		}
	}
	return out, lost, j.closed, j.changed
}

type journalReporter struct {
	j      *journal
	redact []string
}

func (r journalReporter) Log(step int, line string) error {
	for _, s := range r.redact {
		if s != "" {
			line = strings.ReplaceAll(line, s, "••••")
		}
	}
	r.j.add(proto.Frame{Type: proto.FrameLog, Step: step, Line: line})
	return nil
}

func (r journalReporter) Step(ordinal int, status string) error {
	r.j.add(proto.Frame{Type: proto.FrameStep, Step: ordinal, Status: status})
	return nil
}

func (r journalReporter) Result(step int, digest string, exit int) error {
	r.j.add(proto.Frame{Type: proto.FrameResult, Step: step, Digest: digest, Exit: exit})
	return nil
}

func (r journalReporter) Done(status string) error {
	r.j.add(proto.Frame{Type: proto.FrameDone, Status: status})
	return nil
}

func (r journalReporter) Err(msg string) error {
	r.j.add(proto.Frame{Type: proto.FrameError, Error: msg})
	return nil
}

type hostedJob struct {
	key    string
	log    *journal
	cancel context.CancelFunc

	mu         sync.Mutex
	attached   int
	detachedAt time.Time
	finishedAt time.Time
}

func (h *hostedJob) attach() {
	h.mu.Lock()
	h.attached++
	h.mu.Unlock()
}

func (h *hostedJob) detach(now time.Time) {
	h.mu.Lock()
	h.attached--
	if h.attached == 0 {
		h.detachedAt = now
	}
	h.mu.Unlock()
}

func (h *hostedJob) finish(now time.Time) {
	h.mu.Lock()
	h.finishedAt = now
	h.mu.Unlock()
}

// jobHost runs jobs independently of the stream that started them, so a resumable job outlives its tunnel.
type jobHost struct {
	exec Executor

	mu      sync.Mutex
	jobs    map[string]*hostedJob
	running map[*hostedJob]struct{}
	wg      sync.WaitGroup
}

func newJobHost(exec Executor) *jobHost {
	return &jobHost{exec: exec, jobs: map[string]*hostedJob{}, running: map[*hostedJob]struct{}{}}
}

// serve handles one control-plane stream: a new job, or a reattach to a resumable one.
func (h *jobHost) serve(ctx context.Context, stream io.ReadWriter) error {
	dec := json.NewDecoder(stream)
	var spec proto.JobSpec
	if err := dec.Decode(&spec); err != nil {
		logger.Warn("could not read the job spec", "error", err)
		return err
	}
	if spec.Resume != nil {
		return h.resume(stream, dec, spec)
	}

	jobCtx, cancel := context.WithCancel(ctx)
	job := &hostedJob{key: spec.JobKey, log: newJournal(), cancel: cancel}
	h.mu.Lock()
	// A new dispatch of the same key means the control plane gave up on the old attempt.
	if old := h.jobs[job.key]; job.key != "" && old != nil {
		old.cancel()
	}
	if job.key != "" {
		h.jobs[job.key] = job
	}
	h.running[job] = struct{}{}
	h.wg.Add(1)
	h.mu.Unlock()
	go func() {
		defer h.wg.Done()
		defer cancel()
		_ = runJob(jobCtx, spec, h.exec, journalReporter{j: job.log, redact: spec.Redact})
		job.log.close()
		job.finish(time.Now())
		h.mu.Lock()
		delete(h.running, job)
		h.mu.Unlock()
	}()
	return h.stream(job, stream, dec, 0)
}

func (h *jobHost) resume(stream io.ReadWriter, dec *json.Decoder, spec proto.JobSpec) error {
	h.mu.Lock()
	job := h.jobs[spec.JobKey]
	h.mu.Unlock()
	if job == nil {
		return reject(stream, fmt.Sprintf("job %s is no longer on this runner (it restarted or stopped waiting for the control plane)", spec.JobKey))
	}
	logger.Info("control plane reattached to job", "job", spec.JobKey, "after", spec.Resume.After)
	return h.stream(job, stream, dec, spec.Resume.After)
}

// stream sends the job's frames after seq until the job ends or the stream breaks.
func (h *jobHost) stream(job *hostedJob, stream io.ReadWriter, dec *json.Decoder, seq int64) error {
	job.attach()
	defer job.detach(time.Now())

	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			var c proto.Control
			if err := dec.Decode(&c); err != nil {
				// A dropped tunnel and a deliberate close both read as EOF, so only a keyed job may outlive it.
				if job.key == "" {
					job.cancel()
				}
				return
			}
			if c.Cancel {
				job.cancel()
			}
		}
	}()

	fw := proto.NewFrameWriter(stream)
	for {
		frames, lost, finished, changed := job.log.after(seq)
		if lost > 0 {
			if err := fw.Log(jobLog, fmt.Sprintf("[runner] %d lines were dropped while the control plane was disconnected", lost)); err != nil {
				return err
			}
		}
		for _, f := range frames {
			if err := fw.Frame(f); err != nil {
				return err
			}
			seq = f.Seq
		}
		if finished {
			return nil
		}
		select {
		case <-changed:
		case <-gone:
			return io.ErrUnexpectedEOF
		}
	}
}

// reap cancels jobs nobody reattached to in time and forgets finished ones.
func (h *jobHost) reap(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, job := range h.jobs {
		job.mu.Lock()
		attached, detachedAt, finishedAt := job.attached, job.detachedAt, job.finishedAt
		job.mu.Unlock()
		switch {
		case !finishedAt.IsZero():
			if now.Sub(finishedAt) > finishedRetention {
				delete(h.jobs, key)
			}
		case attached == 0 && !detachedAt.IsZero() && now.Sub(detachedAt) > detachTimeout:
			logger.Warn("no control plane reattached; cancelling job", "job", key, "detached_for", took(now.Sub(detachedAt)))
			job.cancel()
		}
	}
}

// stopAll cancels every running job and waits for them to finish.
func (h *jobHost) stopAll() {
	h.mu.Lock()
	for job := range h.running {
		job.cancel()
	}
	h.mu.Unlock()
	h.wg.Wait()
}

func (h *jobHost) reapLoop(ctx context.Context) {
	t := time.NewTicker(reapInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			h.reap(now)
		}
	}
}

func reject(w io.Writer, msg string) error {
	fw := proto.NewFrameWriter(w)
	_ = fw.Err(msg)
	_ = fw.Done(statusFailed)
	return fmt.Errorf("%s", msg)
}

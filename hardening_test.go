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
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miabi-io/runner/proto"
)

func beginTestRun(t *testing.T, fc commander, job proto.JobSpec) *dockerJobRun {
	t.Helper()
	e := newTestExecutor(t, fc)
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(run.Close)
	return run.(*dockerJobRun)
}

func TestBuildRefusesPathsThatEscapeThroughASymlink(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("FROM x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, build := range map[string]*proto.BuildConfig{
		"context":                    {Method: "dockerfile", Context: "ctx"},
		"dockerfile":                 {Method: "dockerfile", Dockerfile: "Dockerfile.link"},
		"dockerfile in a linked dir": {Method: "dockerfile", Dockerfile: "ctx/secret"},
	} {
		t.Run(name, func(t *testing.T) {
			fc := &fakeCommander{digestOut: "reg.example.com/ws/web@sha256:cafe"}
			run := beginTestRun(t, fc, proto.JobSpec{RunID: 1, Repository: "reg.example.com/ws/web"})
			if err := os.Symlink(outside, filepath.Join(run.workdir, "ctx")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(run.workdir, "Dockerfile.link")); err != nil {
				t.Fatal(err)
			}
			_, err := run.Step(context.Background(), proto.StepSpec{Uses: "build", Build: build}, func(string) {})
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("err = %v, want a symlink escape refused", err)
			}
			if fc.called("docker build") {
				t.Errorf("ran a build despite the escape: %v", fc.calls)
			}
		})
	}
}

func TestBuildAcceptsSymlinksThatStayInside(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws/web@sha256:cafe"}
	run := beginTestRun(t, fc, proto.JobSpec{RunID: 1, Repository: "reg.example.com/ws/web"})
	if err := os.MkdirAll(filepath.Join(run.workdir, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run.workdir, "docker", "Dockerfile"), []byte("FROM x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("docker/Dockerfile", filepath.Join(run.workdir, "Dockerfile")); err != nil {
		t.Fatal(err)
	}
	if _, err := run.Step(context.Background(), proto.StepSpec{Uses: "build", Build: &proto.BuildConfig{Method: "dockerfile"}}, func(string) {}); err != nil {
		t.Fatalf("build: %v", err)
	}
}

func TestLineWriterSplitsCarriageReturnsAndLongLines(t *testing.T) {
	var got []string
	w := &lineWriter{emit: func(s string) { got = append(got, s) }}
	_, _ = w.Write([]byte("a\r\nb\rc\r"))
	_, _ = w.Write([]byte("\nd\n"))
	_, _ = w.Write([]byte(strings.Repeat("x", maxLogLine+10)))
	w.flush()
	want := []string{"a", "b", "c", "d", strings.Repeat("x", maxLogLine), strings.Repeat("x", 10)}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %q", got)
	}
}

type blockingStepCommander struct {
	*fakeCommander
	started chan struct{}
}

func (b blockingStepCommander) run(ctx context.Context, dir string, env []string, log func(string), name string, args ...string) (int, error) {
	if name == "docker" && len(args) > 0 && args[0] == "run" {
		b.calls = append(b.calls, name+" "+strings.Join(args, " "))
		close(b.started)
		<-ctx.Done()
		return -1, ctx.Err()
	}
	return b.fakeCommander.run(ctx, dir, env, log, name, args...)
}

func TestCanceledContainerStepRemovesItsContainer(t *testing.T) {
	fc := blockingStepCommander{fakeCommander: &fakeCommander{}, started: make(chan struct{})}
	run := beginTestRun(t, fc, proto.JobSpec{RunID: 7})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-fc.started; cancel() }()

	_, err := run.Step(ctx, proto.StepSpec{Ordinal: 2, Name: "test", Image: "alpine"}, func(string) {})
	if err == nil {
		t.Fatal("a canceled step reported success")
	}
	if !fc.called("capture docker rm -f miabi-run-7-2-") {
		t.Errorf("step container not removed: %v", fc.calls)
	}
}

func TestRunJobStopsWhenTheControlPlaneClosesTheStream(t *testing.T) {
	cp, runner := net.Pipe()
	started := make(chan struct{})
	exec := cancelAwareExecutor{started: started}
	done := make(chan error, 1)
	go func() { done <- testHost(t, exec).serve(context.Background(), runner) }()

	if err := proto.WriteJob(cp, proto.JobSpec{RunID: 9, Steps: []proto.StepSpec{{Ordinal: 0, Name: "slow"}}}); err != nil {
		t.Fatal(err)
	}
	go func() {
		dec := json.NewDecoder(cp)
		for {
			var f proto.Frame
			if dec.Decode(&f) != nil {
				return
			}
		}
	}()
	<-started
	_ = cp.Close()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a canceled job reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("job kept running after the control plane closed the stream")
	}
}

type cancelAwareExecutor struct{ started chan struct{} }

func (c cancelAwareExecutor) Begin(context.Context, proto.JobSpec, func(string)) (JobRun, error) {
	return c, nil
}
func (c cancelAwareExecutor) Close() {}
func (c cancelAwareExecutor) Step(ctx context.Context, _ proto.StepSpec, _ func(string)) (StepResult, error) {
	close(c.started)
	<-ctx.Done()
	return StepResult{}, ctx.Err()
}

func TestBuiltImagesAreRemovedWhenTheJobEnds(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws/web@sha256:cafe"}
	e := newTestExecutor(t, fc)
	run, err := e.Begin(context.Background(), proto.JobSpec{RunNumber: 3, Repository: "reg.example.com/ws/web"}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.Step(context.Background(), proto.StepSpec{Uses: "build"}, func(string) {}); err != nil {
		t.Fatalf("build: %v", err)
	}
	if fc.called("docker image rm") {
		t.Fatal("image removed before the job ended; later steps may still run it")
	}
	run.Close()
	if !fc.called("capture docker image rm reg.example.com/ws/web:run-3") {
		t.Errorf("built image left behind: %v", fc.calls)
	}
}

func TestDigestForPicksTheJobsRepository(t *testing.T) {
	digests := []string{"other.example.com/x/y@sha256:old", "reg.example.com/ws/web@sha256:new"}
	if d := digestsFor("reg.example.com/ws/web", digests); !slices.Equal(d, []string{"sha256:new"}) {
		t.Errorf("digest = %q", d)
	}
	if d := digestsFor("docker.io/miabi/web", []string{"miabi/web@sha256:hub"}); !slices.Equal(d, []string{"sha256:hub"}) {
		t.Errorf("hub digest = %q", d)
	}
	if d := digestsFor("reg.example.com/ws/web", []string{"other.example.com/x/y@sha256:old"}); len(d) != 0 {
		t.Errorf("took another repository's digest %q", d)
	}
}

func TestSweepJobDirsKeepsLiveAndRecentDirs(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	mk := func(name string, mtime time.Time) string {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := mk("miabi-run-1-a", old)
	live := trackJobDir(mk("miabi-run-2-b", old))
	defer releaseJobDir(live)
	recent := mk("miabi-auth-3-c", time.Now())
	unrelated := mk("something-else", old)

	if n := sweepJobDirs(root, staleJobDirAge, time.Now()); n != 1 {
		t.Errorf("removed %d, want 1", n)
	}
	for path, want := range map[string]bool{stale: false, live: true, recent: true, unrelated: true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", filepath.Base(path), err == nil, want)
		}
	}
}

func TestClientTLSRejectsAnUnusableCA(t *testing.T) {
	for _, ca := range []string{"/nonexistent/ca.crt", "bogus", "-----BEGIN CERTIFICATE-----\nnope\n-----END CERTIFICATE-----"} {
		if _, err := clientTLS(Config{CACert: ca}); err == nil {
			t.Errorf("MIABI_CA_CERT=%q accepted", ca)
		}
	}
}

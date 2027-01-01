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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miabi-io/runner/proto"
)

type fakeCommander struct {
	calls     []string
	buildExit int
	pushExit  int
	runExit   int
	digestOut string
	loginErr  error
	logins    int
	env       []string // child env of the last run
	// answer, when set, scripts capture per command line; otherwise capture returns digestOut.
	answer func(cmd string) (string, error)
}

func (f *fakeCommander) run(_ context.Context, _ string, env []string, log func(string), name string, args ...string) (int, error) {
	f.env = env
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	log(name + " output")
	if name == "docker" && len(args) > 0 {
		switch args[0] {
		case "build":
			return f.buildExit, nil
		case "push":
			return f.pushExit, nil
		case "run":
			return f.runExit, nil
		}
	}
	return 0, nil // git clone/checkout
}

// inEnv reports whether the last run received this KEY=VALUE in its child env.
func (f *fakeCommander) inEnv(want string) bool {
	for _, e := range f.env {
		if e == want {
			return true
		}
	}
	return false
}

func (f *fakeCommander) capture(_ context.Context, _, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, "capture "+cmd)
	if f.answer != nil {
		return f.answer(cmd)
	}
	return f.digestOut, nil
}

func (f *fakeCommander) loginStdin(context.Context, string, string, ...string) error {
	f.logins++
	return f.loginErr
}

func (f *fakeCommander) called(substr string) bool {
	for _, c := range f.calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func newTestExecutor(t *testing.T, cmd commander) *dockerExecutor {
	t.Helper()
	return &dockerExecutor{cmd: cmd, docker: "docker", pack: "pack", git: "git", workRoot: t.TempDir(), defaultBuilder: defaultBuilder}
}

func TestBeginCheckoutAndAuth(t *testing.T) {
	fc := &fakeCommander{}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{
		RunID:     5,
		SourceURL: "https://git.example.com/acme/web.git",
		Commit:    "abcdef1234567890",
		Env:       []string{"MIABI_REGISTRY=reg.example.com", "MIABI_REGISTRY_USER=miabi-job", "MIABI_REGISTRY_TOKEN=mb_secret"},
	}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()

	if !fc.called("git clone https://git.example.com/acme/web.git") {
		t.Errorf("expected git clone, calls=%v", fc.calls)
	}
	if !fc.called("git checkout --detach abcdef1234567890") {
		t.Errorf("expected git checkout, calls=%v", fc.calls)
	}
	// No shared/global `docker login` — the credential is isolated per job instead.
	if fc.logins != 0 {
		t.Errorf("expected no global docker login, got %d", fc.logins)
	}
	dr := run.(*dockerJobRun)
	if dr.cfgDir == "" {
		t.Fatal("expected a per-job DOCKER_CONFIG dir")
	}
	// The auth dir must live outside the build context, so a Dockerfile can't COPY the token out.
	if strings.HasPrefix(dr.cfgDir, dr.workdir) {
		t.Errorf("auth dir %q must not be inside the build context %q", dr.cfgDir, dr.workdir)
	}
	data, err := os.ReadFile(filepath.Join(dr.cfgDir, "config.json"))
	if err != nil {
		t.Fatalf("read per-job config.json: %v", err)
	}
	if !strings.Contains(string(data), "reg.example.com") {
		t.Errorf("per-job config missing registry auth: %s", data)
	}
}

// Concurrent jobs must never share a global docker login.
func TestBuildPushUsePerJobDockerConfig(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{
		RunID:      8,
		Repository: "reg.example.com/ws-42/web",
		Commit:     "abcdef1234567890",
		Env:        []string{"MIABI_REGISTRY=reg.example.com", "MIABI_REGISTRY_USER=miabi-job", "MIABI_REGISTRY_TOKEN=mb_secret"},
	}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()
	dr := run.(*dockerJobRun)

	if _, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build"}, func(string) {}); err != nil {
		t.Fatalf("build step: %v", err)
	}
	wantBuild := "env DOCKER_CONFIG=" + dr.cfgDir + " docker build -t reg.example.com/ws-42/web:8 ."
	if !fc.called(wantBuild) {
		t.Errorf("build not wrapped with per-job DOCKER_CONFIG: %v", fc.calls)
	}
	wantPush := "env DOCKER_CONFIG=" + dr.cfgDir + " docker push reg.example.com/ws-42/web:8"
	if !fc.called(wantPush) {
		t.Errorf("push not wrapped with per-job DOCKER_CONFIG: %v", fc.calls)
	}
}

func TestBuildStepPushesByDigest(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{RunID: 6, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()

	res, err := run.Step(context.Background(), proto.StepSpec{Ordinal: 0, Name: "build", Uses: "build"}, func(string) {})
	if err != nil {
		t.Fatalf("build step: %v", err)
	}
	if res.Digest != "sha256:cafebabe" {
		t.Errorf("digest = %q, want sha256:cafebabe", res.Digest)
	}
	// Tag is the deploy id (RunID) for a deploy build; build then push then inspect.
	if !fc.called("docker build -t reg.example.com/ws-42/web:6 .") {
		t.Errorf("build command wrong: %v", fc.calls)
	}
	if !fc.called("docker push reg.example.com/ws-42/web:6") {
		t.Errorf("push command missing: %v", fc.calls)
	}
}

func TestBuildStepBuildpack(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{RunID: 7, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()

	step := proto.StepSpec{Name: "build", Uses: "build", Build: &proto.BuildConfig{
		Method:     "buildpack",
		Builder:    "paketobuildpacks/builder-jammy-base",
		Buildpacks: []string{"paketo-buildpacks/nodejs"},
		BuildEnv:   map[string]string{"BP_NODE_VERSION": "20"},
	}}
	res, err := run.Step(context.Background(), step, func(string) {})
	if err != nil {
		t.Fatalf("build step: %v", err)
	}
	if res.Digest != "sha256:cafebabe" {
		t.Errorf("digest = %q, want sha256:cafebabe", res.Digest)
	}
	if !fc.called("pack build reg.example.com/ws-42/web:7 --path . --builder paketobuildpacks/builder-jammy-base") {
		t.Errorf("pack build command wrong: %v", fc.calls)
	}
	if !fc.called("--buildpack paketo-buildpacks/nodejs") || !fc.called("--env BP_NODE_VERSION=20") {
		t.Errorf("buildpack/env flags missing: %v", fc.calls)
	}
	if fc.called("docker build") {
		t.Error("buildpack build must not invoke docker build")
	}
	if !fc.called("docker push reg.example.com/ws-42/web:7") {
		t.Errorf("push missing after buildpack build: %v", fc.calls)
	}
}

func TestResolveBuildMethod(t *testing.T) {
	dir := t.TempDir()
	if got := resolveBuildMethod(dir, nil); got != "dockerfile" {
		t.Errorf("nil config = %q, want dockerfile (historical default)", got)
	}
	if got := resolveBuildMethod(dir, &proto.BuildConfig{Method: "buildpack"}); got != "buildpack" {
		t.Errorf("explicit buildpack = %q", got)
	}
	if got := resolveBuildMethod(dir, &proto.BuildConfig{Method: "auto"}); got != "buildpack" {
		t.Errorf("auto with no Dockerfile = %q, want buildpack", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveBuildMethod(dir, &proto.BuildConfig{Method: "auto"}); got != "dockerfile" {
		t.Errorf("auto with a Dockerfile = %q, want dockerfile", got)
	}
}

func TestBuildStepFailsOnNonZeroBuild(t *testing.T) {
	fc := &fakeCommander{buildExit: 1}
	e := newTestExecutor(t, fc)
	run, _ := e.Begin(context.Background(), proto.JobSpec{Repository: "reg/x"}, func(string) {})
	defer run.Close()
	res, err := run.Step(context.Background(), proto.StepSpec{Uses: "build"}, func(string) {})
	if err != nil {
		t.Fatalf("a failed build is not a runner error: %v", err)
	}
	if res.Exit != 1 {
		t.Errorf("exit = %d, want 1", res.Exit)
	}
	if fc.called("docker push") {
		t.Error("must not push after a failed build")
	}
}

func TestContainerStepMountsWorkspace(t *testing.T) {
	fc := &fakeCommander{}
	e := newTestExecutor(t, fc)
	run, _ := e.Begin(context.Background(), proto.JobSpec{Env: []string{"FOO=bar"}}, func(string) {})
	defer run.Close()
	// The runner uses Run as the entrypoint so an image's own ENTRYPOINT can't swallow it.
	_, err := run.Step(context.Background(), proto.StepSpec{
		Name: "test", Image: "golang:1.25", Env: []string{"CI=true"}, Run: []string{"sh", "-c", "go test ./..."},
	}, func(string) {})
	if err != nil {
		t.Fatalf("container step: %v", err)
	}
	if !fc.called("docker run --rm -w /workspace -v") || !fc.called("--entrypoint sh golang:1.25 -c go test ./...") {
		t.Errorf("container run command wrong: %v", fc.calls)
	}
	if !fc.called("-e FOO") || !fc.called("-e CI") {
		t.Errorf("job + step env not passed through: %v", fc.calls)
	}
	if !fc.inEnv("FOO=bar") || !fc.inEnv("CI=true") {
		t.Errorf("job + step env not injected: %v", fc.env)
	}
}

func TestContainerStepSeesBuiltImage(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{RunNumber: 57, Repository: "reg.example.com/ws-42/web"}
	run, _ := e.Begin(context.Background(), job, func(string) {})
	defer run.Close()

	if _, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build"}, func(string) {}); err != nil {
		t.Fatalf("build step: %v", err)
	}
	if _, err := run.Step(context.Background(), proto.StepSpec{
		Name: "scan", Image: "aquasec/trivy:latest",
		Run: []string{"sh", "-c", "trivy image $MIABI_IMAGE"},
	}, func(string) {}); err != nil {
		t.Fatalf("scan step: %v", err)
	}
	if !fc.inEnv("MIABI_IMAGE=reg.example.com/ws-42/web:run-57") {
		t.Errorf("MIABI_IMAGE not exported to the scan step: %v", fc.env)
	}
	if !fc.inEnv("MIABI_IMAGE_DIGEST=reg.example.com/ws-42/web@sha256:cafebabe") {
		t.Errorf("MIABI_IMAGE_DIGEST not exported: %v", fc.env)
	}
}

func TestStepEnvExportPropagates(t *testing.T) {
	fc := &fakeCommander{}
	e := newTestExecutor(t, fc)
	run, _ := e.Begin(context.Background(), proto.JobSpec{}, func(string) {})
	defer run.Close()
	// Stand in for an earlier step running `echo VERSION=1.2.3 >> $MIABI_ENV`.
	run.(*dockerJobRun).exportEnv("VERSION", "1.2.3")

	if _, err := run.Step(context.Background(), proto.StepSpec{
		Name: "use", Image: "alpine", Run: []string{"sh", "-c", "echo $VERSION"},
	}, func(string) {}); err != nil {
		t.Fatalf("step: %v", err)
	}
	if !fc.inEnv("VERSION=1.2.3") {
		t.Errorf("exported var not propagated to the next step: %v", fc.env)
	}
	if !fc.called(":/miabi/env") || !fc.called("-e MIABI_ENV=/miabi/env") {
		t.Errorf("$MIABI_ENV file not mounted into the step: %v", fc.calls)
	}
}

// A step with no run command runs the image's own entrypoint/CMD — no override.
func TestContainerStepNoRunKeepsEntrypoint(t *testing.T) {
	fc := &fakeCommander{}
	e := newTestExecutor(t, fc)
	run, _ := e.Begin(context.Background(), proto.JobSpec{}, func(string) {})
	defer run.Close()
	if _, err := run.Step(context.Background(), proto.StepSpec{
		Name: "smoke", Image: "ghcr.io/acme/smoke:latest",
	}, func(string) {}); err != nil {
		t.Fatalf("container step: %v", err)
	}
	for _, c := range fc.calls {
		if strings.Contains(c, "--entrypoint") {
			t.Errorf("no run command should leave the entrypoint untouched: %v", fc.calls)
		}
	}
}

func TestDeployStepIsNoop(t *testing.T) {
	fc := &fakeCommander{}
	e := newTestExecutor(t, fc)
	run, _ := e.Begin(context.Background(), proto.JobSpec{}, func(string) {})
	defer run.Close()
	res, err := run.Step(context.Background(), proto.StepSpec{Uses: "deploy"}, func(string) {})
	if err != nil || res.Exit != 0 {
		t.Fatalf("deploy step should be a no-op success, got exit=%d err=%v", res.Exit, err)
	}
	if len(fc.calls) != 0 {
		t.Errorf("deploy must not run any command, got %v", fc.calls)
	}
}

// A custom dockerfile path becomes -f, and the context stays independent of it (monorepo docker/Dockerfile).
func TestBuildStepDockerfileAndContext(t *testing.T) {
	cases := []struct {
		name  string
		build *proto.BuildConfig
		want  string
	}{
		{
			"defaults are unchanged",
			nil,
			"docker build -t reg.example.com/ws-42/web:9 .",
		},
		{
			"custom dockerfile, default context",
			&proto.BuildConfig{Method: "dockerfile", Dockerfile: "docker/Dockerfile"},
			"docker build -t reg.example.com/ws-42/web:9 -f docker/Dockerfile .",
		},
		{
			"custom context, default dockerfile",
			&proto.BuildConfig{Method: "dockerfile", Context: "services/api"},
			"docker build -t reg.example.com/ws-42/web:9 services/api",
		},
		{
			"both, independently",
			&proto.BuildConfig{Method: "dockerfile", Dockerfile: "docker/Dockerfile", Context: "services/api"},
			"docker build -t reg.example.com/ws-42/web:9 -f docker/Dockerfile services/api",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
			e := newTestExecutor(t, fc)
			job := proto.JobSpec{RunID: 9, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
			run, err := e.Begin(context.Background(), job, func(string) {})
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer run.Close()
			// The context directory must exist in the checked-out source.
			if tc.build != nil && tc.build.Context != "" {
				if err := os.MkdirAll(filepath.Join(run.(*dockerJobRun).workdir, tc.build.Context), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := run.Step(context.Background(),
				proto.StepSpec{Ordinal: 0, Name: "build", Uses: "build", Build: tc.build},
				func(string) {}); err != nil {
				t.Fatalf("build step: %v", err)
			}
			if !fc.called(tc.want) {
				t.Errorf("build command wrong:\n got %v\n want %q", fc.calls, tc.want)
			}
		})
	}
}

// The runner re-checks contexts: an escaping path would hand the build the runner's own filesystem.
func TestBuildStepRejectsEscapingContext(t *testing.T) {
	for _, bad := range []string{"/etc", "../../etc", "sub/../../.."} {
		t.Run(bad, func(t *testing.T) {
			fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
			e := newTestExecutor(t, fc)
			job := proto.JobSpec{RunID: 10, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
			run, err := e.Begin(context.Background(), job, func(string) {})
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer run.Close()
			_, err = run.Step(context.Background(), proto.StepSpec{
				Ordinal: 0, Name: "build", Uses: "build",
				Build: &proto.BuildConfig{Method: "dockerfile", Context: bad},
			}, func(string) {})
			if err == nil {
				t.Fatalf("accepted context %q — the build would read outside the repository", bad)
			}
			for _, c := range fc.calls {
				if strings.HasPrefix(c, "docker build") {
					t.Errorf("ran a build despite the bad context: %q", c)
				}
			}
		})
	}
}

// Build args must sit before the positional context; docker reads the context as the last argument.
func TestBuildStepBuildArgs(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{RunID: 11, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()

	if _, err := run.Step(context.Background(), proto.StepSpec{
		Ordinal: 0, Name: "build", Uses: "build",
		Build: &proto.BuildConfig{
			Method:     "dockerfile",
			Dockerfile: "docker/Dockerfile",
			BuildArgs:  map[string]string{"VERSION": "1.2.3", "APP_ENV": "prod"},
		},
	}, func(string) {}); err != nil {
		t.Fatalf("build step: %v", err)
	}

	want := "docker build -t reg.example.com/ws-42/web:11 -f docker/Dockerfile " +
		"--build-arg APP_ENV=prod --build-arg VERSION=1.2.3 ."
	if !fc.called(want) {
		t.Errorf("build command wrong:\n got %v\n want %q", fc.calls, want)
	}
}

// argv is readable by every local user via ps, so secrets must stay out of it.
func TestContainerStepKeepsEnvValuesOutOfArgv(t *testing.T) {
	f := &fakeCommander{}
	e := &dockerExecutor{cmd: f, docker: "docker", git: "git", workRoot: t.TempDir()}
	job := proto.JobSpec{RunID: 1, Env: []string{"MIABI_REGISTRY_TOKEN=reg_s3cret"}}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()

	step := proto.StepSpec{
		Ordinal: 0, Name: "test", Image: "node:22",
		Run: []string{"sh", "-c", "npm test"},
		Env: []string{"NPM_TOKEN=npm_live_SECRET", "CI=true"},
	}
	if _, err := run.Step(context.Background(), step, func(string) {}); err != nil {
		t.Fatal(err)
	}

	argv := strings.Join(f.calls, " ")
	for _, secret := range []string{"npm_live_SECRET", "reg_s3cret"} {
		if strings.Contains(argv, secret) {
			t.Errorf("secret %q appeared in the command line: %s", secret, argv)
		}
	}
	// The names are still passed, so docker forwards them from our environment.
	for _, name := range []string{"-e NPM_TOKEN", "-e CI", "-e MIABI_REGISTRY_TOKEN"} {
		if !strings.Contains(argv, name) {
			t.Errorf("argv is missing %q: %s", name, argv)
		}
	}
	child := strings.Join(f.env, " ")
	for _, want := range []string{"NPM_TOKEN=npm_live_SECRET", "CI=true", "MIABI_REGISTRY_TOKEN=reg_s3cret"} {
		if !strings.Contains(child, want) {
			t.Errorf("child env is missing %q: %v", want, f.env)
		}
	}
}

// Step env wins over the job's, matching the control plane's documented precedence.
func TestContainerStepEnvPrecedence(t *testing.T) {
	f := &fakeCommander{}
	e := &dockerExecutor{cmd: f, docker: "docker", git: "git", workRoot: t.TempDir()}
	job := proto.JobSpec{RunID: 1, Env: []string{"SHARED=pipeline"}}
	run, _ := e.Begin(context.Background(), job, func(string) {})
	defer run.Close()

	step := proto.StepSpec{Ordinal: 0, Name: "s", Image: "x", Env: []string{"SHARED=step"}}
	if _, err := run.Step(context.Background(), step, func(string) {}); err != nil {
		t.Fatal(err)
	}
	var last string
	for _, e := range f.env {
		if strings.HasPrefix(e, "SHARED=") {
			last = e
		}
	}
	if last != "SHARED=step" {
		t.Errorf("effective SHARED = %q, want the step's value", last)
	}
}

// Caching stays the default: a no-cache build costs minutes, so it is never implicit.
func TestBuildStepNoCache(t *testing.T) {
	cases := []struct {
		name    string
		build   *proto.BuildConfig
		want    string
		notWant string
	}{
		{
			"dockerfile builds cached by default",
			&proto.BuildConfig{Method: "dockerfile"},
			"docker build -t reg.example.com/ws-42/web:11 .",
			"--no-cache",
		},
		{
			"dockerfile no-cache",
			&proto.BuildConfig{Method: "dockerfile", NoCache: true},
			"docker build -t reg.example.com/ws-42/web:11 --no-cache .",
			"",
		},
		{
			"no-cache alongside a custom dockerfile and args",
			&proto.BuildConfig{Method: "dockerfile", Dockerfile: "docker/Dockerfile", NoCache: true, BuildArgs: map[string]string{"VERSION": "2"}},
			"docker build -t reg.example.com/ws-42/web:11 --no-cache -f docker/Dockerfile --build-arg VERSION=2 .",
			"",
		},
		{
			"buildpack no-cache clears the cache volume",
			&proto.BuildConfig{Method: "buildpack", Builder: "paketobuildpacks/builder-jammy-base", NoCache: true},
			"--clear-cache",
			"",
		},
		{
			"buildpack builds cached by default",
			&proto.BuildConfig{Method: "buildpack", Builder: "paketobuildpacks/builder-jammy-base"},
			"pack build reg.example.com/ws-42/web:11",
			"--clear-cache",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
			e := newTestExecutor(t, fc)
			job := proto.JobSpec{RunID: 11, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
			run, err := e.Begin(context.Background(), job, func(string) {})
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer run.Close()
			if _, err := run.Step(context.Background(),
				proto.StepSpec{Ordinal: 0, Name: "build", Uses: "build", Build: tc.build},
				func(string) {}); err != nil {
				t.Fatalf("build step: %v", err)
			}
			if !fc.called(tc.want) {
				t.Errorf("build command wrong:\n got %v\n want %q", fc.calls, tc.want)
			}
			if tc.notWant != "" && fc.called(tc.notWant) {
				t.Errorf("build command must not carry %q: %v", tc.notWant, fc.calls)
			}
		})
	}
}

type exitCommander struct {
	fakeCommander
	code int
	err  error
}

func (f *exitCommander) run(context.Context, string, []string, func(string), string, ...string) (int, error) {
	return f.code, f.err
}

func TestGitCheckoutErrorNamesTheExitStatus(t *testing.T) {
	cases := []struct {
		name string
		code int
		err  error
		want string
	}{
		{"non-zero exit", 128, nil, "git clone failed: exit status 128"},
		{"failed to start", -1, errors.New("exec: \"git\": executable file not found"), "git clone failed: exec: \"git\": executable file not found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := gitCheckout(context.Background(), &exitCommander{code: c.code, err: c.err}, "git", t.TempDir(), proto.JobSpec{SourceURL: "x"}, func(string) {})
			if err == nil || err.Error() != c.want {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestBuildStepTargetAndSecrets(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	job := proto.JobSpec{RunID: 12, Repository: "reg.example.com/ws-42/web", Commit: "abcdef1234567890"}
	run, err := e.Begin(context.Background(), job, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()

	if _, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build", Build: &proto.BuildConfig{
		Method:       "dockerfile",
		Target:       "runtime",
		BuildSecrets: map[string]string{"NPM_TOKEN": "s3cret-value"},
	}}, func(string) {}); err != nil {
		t.Fatalf("build step: %v", err)
	}
	if !fc.called("docker build -t reg.example.com/ws-42/web:12 --target runtime --secret id=NPM_TOKEN,env=MIABI_BUILD_SECRET_NPM_TOKEN .") {
		t.Errorf("build command wrong: %v", fc.calls)
	}
	if fc.called("s3cret-value") {
		t.Error("a build secret value reached argv")
	}
}

func TestBuildStepSecretReachesBuildEnv(t *testing.T) {
	fc := &recordEnvCommander{fakeCommander: fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}}
	e := newTestExecutor(t, fc)
	run, err := e.Begin(context.Background(), proto.JobSpec{RunID: 13, Repository: "reg.example.com/ws-42/web"}, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()
	if _, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build", Build: &proto.BuildConfig{
		Method: "dockerfile", BuildSecrets: map[string]string{"NPM_TOKEN": "s3cret-value"},
	}}, func(string) {}); err != nil {
		t.Fatalf("build step: %v", err)
	}
	if !slicesContains(fc.buildEnv, "MIABI_BUILD_SECRET_NPM_TOKEN=s3cret-value") || !slicesContains(fc.buildEnv, "DOCKER_BUILDKIT=1") {
		t.Errorf("build env = %v", fc.buildEnv)
	}
}

type recordEnvCommander struct {
	fakeCommander
	buildEnv []string
}

func (r *recordEnvCommander) run(ctx context.Context, dir string, env []string, log func(string), name string, args ...string) (int, error) {
	if name == "docker" && len(args) > 0 && args[0] == "build" {
		r.buildEnv = env
	}
	return r.fakeCommander.run(ctx, dir, env, log, name, args...)
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestBuildStepBuildpackUsesContext(t *testing.T) {
	fc := &fakeCommander{digestOut: "reg.example.com/ws-42/web@sha256:cafebabe"}
	e := newTestExecutor(t, fc)
	run, err := e.Begin(context.Background(), proto.JobSpec{RunID: 14, Repository: "reg.example.com/ws-42/web"}, func(string) {})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer run.Close()
	wd := run.(*dockerJobRun).workdir
	if err := os.MkdirAll(filepath.Join(wd, "services", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build", Build: &proto.BuildConfig{
		Method: "buildpack", Context: "services/web",
	}}, func(string) {}); err != nil {
		t.Fatalf("build step: %v", err)
	}
	if !fc.called("--path services/web") {
		t.Errorf("pack path wrong: %v", fc.calls)
	}
}

func TestBuildStepBuildpackRefusesDockerfileOptions(t *testing.T) {
	for name, cfg := range map[string]*proto.BuildConfig{
		"target":  {Method: "buildpack", Target: "runtime"},
		"secrets": {Method: "buildpack", BuildSecrets: map[string]string{"K": "v"}},
	} {
		t.Run(name, func(t *testing.T) {
			fc := &fakeCommander{}
			e := newTestExecutor(t, fc)
			run, err := e.Begin(context.Background(), proto.JobSpec{RunID: 15, Repository: "reg.example.com/ws-42/web"}, func(string) {})
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			defer run.Close()
			if _, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build", Build: cfg}, func(string) {}); err == nil {
				t.Fatal("want an error")
			}
			if fc.called("pack build") {
				t.Error("pack ran anyway")
			}
		})
	}
}

func TestPodmanBuildsAndSteps(t *testing.T) {
	for engine, podman := range map[string]bool{"Podman Engine\nConmon\n": true, "Engine\ncontainerd\nrunc\n": false} {
		fc := &fakeCommander{}
		fc.answer = func(cmd string) (string, error) {
			if strings.HasPrefix(cmd, "docker version") {
				return engine, nil
			}
			return "reg.example.com/ws-42/web@sha256:cafebabe", nil
		}
		run, err := newTestExecutor(t, fc).Begin(context.Background(), proto.JobSpec{RunID: 6, Repository: "reg.example.com/ws-42/web"}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		defer run.Close()
		for _, step := range []proto.StepSpec{{Name: "build", Uses: "build"}, {Name: "test", Image: "alpine", Run: []string{"true"}}} {
			if _, err := run.Step(context.Background(), step, func(string) {}); err != nil {
				t.Fatal(err)
			}
		}
		for _, want := range []string{"docker build -t reg.example.com/ws-42/web:6 --load .", ":/workspace:z ", ":/miabi/env:z "} {
			if fc.called(want) != podman {
				t.Errorf("podman=%v: %q called = %v\n%v", podman, want, !podman, fc.calls)
			}
		}
	}
}

func TestPodmanReportsTheDigestTheRegistryHas(t *testing.T) {
	const repo = "reg.example.com/ws-42/web"
	fc := &fakeCommander{}
	fc.answer = func(cmd string) (string, error) {
		switch {
		case strings.HasPrefix(cmd, "docker version"):
			return "Podman Engine\n", nil
		case strings.HasPrefix(cmd, "docker inspect"):
			return repo + "@sha256:local\n" + repo + "@sha256:pushed", nil
		case strings.HasSuffix(cmd, "@sha256:local"):
			return "", errors.New("manifest unknown")
		}
		return "", nil
	}
	run, err := newTestExecutor(t, fc).Begin(context.Background(), proto.JobSpec{RunID: 6, Repository: repo}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	res, err := run.Step(context.Background(), proto.StepSpec{Name: "build", Uses: "build"}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != "sha256:pushed" {
		t.Errorf("digest = %q, want the pushed one", res.Digest)
	}
}

func TestPodmanIsAskedAgainAfterAFailure(t *testing.T) {
	down := true
	fc := &fakeCommander{answer: func(string) (string, error) {
		if down {
			return "", errors.New("cannot connect")
		}
		return "Podman Engine\n", nil
	}}
	e := newTestExecutor(t, fc)
	if e.isPodman(context.Background()) {
		t.Fatal("a daemon that is down was taken for Podman")
	}
	down = false
	if !e.isPodman(context.Background()) {
		t.Fatal("the failed answer was kept")
	}
}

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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jkaninda/logger"
)

const (
	housekeepingInterval = 6 * time.Hour
	// staleJobDirAge only matters for a dir no live job holds, so it just keeps clear of another runner sharing the root.
	staleJobDirAge    = time.Hour
	defaultPruneAfter = 7 * 24 * time.Hour
)

var jobDirPrefixes = []string{"miabi-run-", "miabi-auth-", "miabi-env-"}

// activeJobDirs holds the workspaces, auth dirs and env files of running jobs, which the sweep must never touch.
var activeJobDirs sync.Map

func trackJobDir(path string) string {
	activeJobDirs.Store(path, struct{}{})
	return path
}

func releaseJobDir(path string) {
	if path != "" {
		_ = os.RemoveAll(path)
		activeJobDirs.Delete(path)
	}
}

// housekeep runs until ctx is cancelled; prune is nil for a backend with nothing to prune.
func housekeep(ctx context.Context, root string, prune func(context.Context)) {
	for {
		if n := sweepJobDirs(root, staleJobDirAge, time.Now()); n > 0 {
			logger.Info("removed workspaces left by interrupted jobs", "count", n, "dir", root)
		}
		if prune != nil {
			prune(ctx)
		}
		t := time.NewTimer(housekeepingInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func sweepJobDirs(root string, maxAge time.Duration, now time.Time) int {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		if !isJobDir(e.Name()) {
			continue
		}
		path := filepath.Join(root, e.Name())
		if _, live := activeJobDirs.Load(path); live {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < maxAge {
			continue
		}
		if os.RemoveAll(path) == nil {
			removed++
		}
	}
	return removed
}

func isJobDir(name string) bool {
	for _, p := range jobDirPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// prune drops build cache and dangling images unused for longer than after; images a job built are removed at its end.
func (e *dockerExecutor) prune(after time.Duration) func(context.Context) {
	until := "until=" + after.String()
	return func(ctx context.Context) {
		for _, args := range [][]string{
			{"builder", "prune", "-f", "--filter", until},
			{"image", "prune", "-f", "--filter", until},
		} {
			if _, err := e.cmd.capture(ctx, "", e.docker, args...); err != nil && ctx.Err() == nil {
				logger.Warn("docker prune failed", "command", strings.Join(args[:2], " "), "error", err)
			}
		}
		// Fails harmlessly when no multi-platform build has created the builder yet.
		_, _ = e.cmd.capture(ctx, "", "env", "BUILDX_CONFIG="+e.buildxConfig, e.docker,
			"buildx", "prune", "--builder", multiPlatformBuilder, "-f", "--filter", until)
	}
}

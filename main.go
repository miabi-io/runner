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

// Command miabi-runner dials the control plane and runs leased build jobs on its own local Docker/BuildKit daemon.
package main

import (
	"context"
	"os/signal"
	"strings"
	"syscall"
	"time"

	goutils "github.com/jkaninda/go-utils"
	"github.com/jkaninda/logger"
)

// version is set at build time: -ldflags "-X main.version=1.0.0".
var version = "dev"

func main() {
	controlURL := strings.TrimRight(goutils.Env("MIABI_CONTROL_URL", goutils.Env("MIABI_API_URL", "")), "/")
	token := goutils.Env("MIABI_RUNNER_TOKEN", "")
	insecure := goutils.EnvBool("MIABI_RUNNER_INSECURE_SKIP_VERIFY", false)
	if goutils.EnvBool("MIABI_DEV_MODE", false) {
		logger.New(logger.WithDebugLevel())
	} else {
		logger.New(logger.WithJSONFormat(), logger.WithInfoLevel())
	}

	cfg := Config{
		ControlURL: controlURL,
		Token:      token,
		Insecure:   insecure,
		CACert:     goutils.Env("MIABI_CA_CERT", ""),
		Version:    version,
		Builder:    goutils.Env("MIABI_RUNNER_BUILDER", "docker"),
		PruneAfter: pruneAfter(),
	}
	if cfg.ControlURL == "" || cfg.Token == "" {
		logger.Fatal("MIABI_CONTROL_URL and MIABI_RUNNER_TOKEN are required")
	}
	tlsCfg, err := clientTLS(cfg)
	if err != nil {
		logger.Fatal("invalid TLS configuration", "error", err)
	}
	cfg.TLS = tlsCfg

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	logger.Info("miabi-runner starting", "version", version, "control_url", cfg.ControlURL)
	if err := Run(ctx, cfg); err != nil && err != context.Canceled {
		logger.Fatal("runner error", "error", err)
	}
	logger.Info("runner stopped")
}

// pruneAfter reads MIABI_RUNNER_PRUNE_AFTER; 0 turns pruning off.
func pruneAfter() time.Duration {
	v := goutils.Env("MIABI_RUNNER_PRUNE_AFTER", "")
	if v == "" {
		return defaultPruneAfter
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		logger.Warn("invalid MIABI_RUNNER_PRUNE_AFTER, using the default", "value", v, "default", defaultPruneAfter)
		return defaultPruneAfter
	}
	return d
}

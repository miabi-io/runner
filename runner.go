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
	"crypto/tls"
	"net"
	"net/http"
	"runtime"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/jkaninda/logger"
	"github.com/jkaninda/wstunnel"
	"github.com/miabi-io/runner/proto"
)

// Distinct scope from the node agent's /api/v1/agent/connect.
const connectPath = "/api/v1/runner/connect"

// Config configures the runner runtime.
type Config struct {
	ControlURL string // e.g. https://miabi.example.com
	Token      string // registration token (mbr_...)
	Insecure   bool   // skip TLS verification of the control plane
	CACert     string // PEM, base64 PEM or path of the CA that signed the control plane's certificate
	TLS        *tls.Config
	Version    string // runner build version, reported to the control plane
	Builder    string // build backend: "docker" (default) or "buildkit" (rootless)
	// PruneAfter drops docker build cache and dangling images unused this long; 0 turns pruning off.
	PruneAfter time.Duration
}

// Run stays registered until ctx is cancelled, reconnecting with exponential backoff.
func Run(ctx context.Context, cfg Config) error {
	var exec Executor
	if cfg.Builder == "buildkit" {
		bk := newBuildkitExecutor()
		go housekeep(ctx, bk.workRoot, nil)
		exec = bk
	} else {
		docker := newDockerExecutor()
		docker.checkHostPaths()
		var prune func(context.Context)
		if cfg.PruneAfter > 0 {
			prune = docker.prune(cfg.PruneAfter)
		}
		go housekeep(ctx, docker.workRoot, prune)
		exec = docker
	}
	host := newJobHost(exec)
	go host.reapLoop(ctx)
	opts := wstunnel.ClientOptions{
		URL:      wstunnel.URL(cfg.ControlURL, connectPath),
		Header:   authHeader(cfg),
		Dialer:   tlsDialer(cfg),
		Insecure: cfg.Insecure,
		OnConnect: func() {
			logger.Info("connected to control plane", "control_url", cfg.ControlURL)
		},
		OnError: func(err error) {
			logger.Warn("runner disconnected", "error", err)
		},
	}

	return wstunnel.Serve(ctx, opts, func(_ context.Context, sess *yamux.Session) error {
		for {
			stream, err := sess.AcceptStream()
			if err != nil {
				return err
			}
			// The process context, not the tunnel's: a resumable job keeps running when the tunnel drops.
			go serveStream(ctx, host, stream)
		}
	})
}

func serveStream(ctx context.Context, host *jobHost, stream net.Conn) {
	defer func() { _ = stream.Close() }()
	_ = host.serve(ctx, stream)
}

// The control plane records these platform facts and uses them for label/arch scheduling.
func authHeader(cfg Config) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+cfg.Token)
	h.Set("X-Runner-OS", runtime.GOOS)
	h.Set("X-Runner-Arch", runtime.GOARCH)
	h.Set("X-Runner-Version", cfg.Version)
	h.Set(proto.HeaderFeatures, proto.FeatureMultiPlatform+","+proto.FeatureResume+","+proto.FeatureBuildOptions)
	return h
}

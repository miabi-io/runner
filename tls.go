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
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/gorilla/websocket"
	"github.com/jkaninda/logger"
)

func tlsDialer(cfg Config) *websocket.Dialer {
	if cfg.TLS == nil {
		return nil
	}
	d := *websocket.DefaultDialer
	d.TLSClientConfig = cfg.TLS.Clone()
	return &d
}

func clientTLS(cfg Config) (*tls.Config, error) {
	pem, err := caPEM(cfg.CACert)
	if err != nil {
		return nil, err
	}

	// Insecure wins if both are set, but warn that the supplied CA then does nothing.
	if cfg.Insecure {
		if pem != "" {
			logger.Warn("MIABI_CA_CERT is ignored because TLS verification is disabled: " +
				"the runner accepts ANY certificate. Drop MIABI_RUNNER_INSECURE_SKIP_VERIFY to have the CA actually verify one.")
		}
		logger.Warn("TLS verification is DISABLED: the runner accepts any certificate for the control plane. " +
			"Anyone able to intercept this connection can impersonate the control plane and receive job credentials.")
		return &tls.Config{InsecureSkipVerify: true}, nil //nolint:gosec // explicit, warned-about opt-in
	}
	if pem == "" {
		return nil, nil // publicly-trusted certificate: the system pool is right
	}

	// Add to the system pool rather than replace it, so a public cert still verifies.
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM([]byte(pem)) {
		return nil, errors.New("MIABI_CA_CERT does not contain a valid PEM certificate")
	}
	logger.Info("trusting a custom certificate authority for the control plane")
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

// MIABI_CA_CERT accepts inline PEM, base64 PEM (newlines don't survive env transports), or a file path.
func caPEM(v string) (string, error) {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return "", nil
	case strings.Contains(v, "BEGIN CERTIFICATE"):
		return v, nil
	case strings.HasPrefix(v, "/"):
		return readCAFile(v)
	}
	// Fall back to reading it as a path so a relative one still works.
	if decoded, err := base64.StdEncoding.DecodeString(v); err == nil &&
		strings.Contains(string(decoded), "BEGIN CERTIFICATE") {
		return string(decoded), nil
	}
	return readCAFile(v)
}

func readCAFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("MIABI_CA_CERT is not a PEM certificate and could not be read as a file: %w", err)
	}
	return string(b), nil
}

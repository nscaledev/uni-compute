/*
Copyright 2024-2025 the Unikorn Authors.
Copyright 2026 Nscale.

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

package main

import (
	"context"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	unikornv1 "github.com/unikorn-cloud/compute/pkg/apis/unikorn/v1alpha1"
	"github.com/unikorn-cloud/compute/pkg/constants"
	"github.com/unikorn-cloud/compute/pkg/server"
	"github.com/unikorn-cloud/core/pkg/client"
	"github.com/unikorn-cloud/core/pkg/options"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

// shutdownTimeout bounds the drain of requests in flight. The chart's
// termination grace period must exceed it plus the preStop sleep before it
// and core's 35s final scrape after it.
const shutdownTimeout = 10 * time.Second

// start is the entry point to server.
func start() {
	s := &server.Server{}
	s.AddFlags(pflag.CommandLine)

	pflag.Parse()

	// Get logging going first, log sinks will expect JSON formatted output for everything.
	s.SetupLogging()

	logger := log.Log.WithName(constants.Application)

	// Hello World!
	logger.Info("service starting", "application", constants.Application, "version", constants.Version, "revision", constants.Revision)

	// Create a root context for things to hang off of.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := s.SetupTelemetry(ctx); err != nil {
		logger.Error(err, "failed to setup telemetry")

		return
	}

	client, err := client.New(ctx, unikornv1.AddToScheme)
	if err != nil {
		logger.Error(err, "failed to create client")

		return
	}

	server, err := s.GetServer(client)
	if err != nil {
		logger.Error(err, "failed to setup Handler")

		return
	}

	// SIGTERM stops the server; background work on the root context, such as
	// the client's informers, stops only once the drain and final metrics
	// scrape are done.
	stopCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()

	serve := func(ctx context.Context) error {
		return options.ServeHTTP(ctx, server, server.ListenAndServe, shutdownTimeout)
	}

	if err := s.CoreOptions.RunWithMetrics(stopCtx, ":8080", serve); err != nil {
		logger.Error(err, "unexpected server error")
	}
}

func main() {
	start()
}

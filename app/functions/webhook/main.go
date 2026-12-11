// SPDX-FileCopyrightText: Copyright (c) 2016-2026, CloudZero, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-obvious/server"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	_ "github.com/KimMachineGun/automemlimit"
	"github.com/cloudzero/cloudzero-agent/app/build"
	config "github.com/cloudzero/cloudzero-agent/app/config/webhook"
	"github.com/cloudzero/cloudzero-agent/app/domain/housekeeper"
	"github.com/cloudzero/cloudzero-agent/app/domain/monitor"
	"github.com/cloudzero/cloudzero-agent/app/domain/pusher"
	"github.com/cloudzero/cloudzero-agent/app/domain/webhook"
	"github.com/cloudzero/cloudzero-agent/app/domain/webhook/backfiller"
	"github.com/cloudzero/cloudzero-agent/app/handlers"
	"github.com/cloudzero/cloudzero-agent/app/http/middleware"
	"github.com/cloudzero/cloudzero-agent/app/logging"
	"github.com/cloudzero/cloudzero-agent/app/storage/repo"
	"github.com/cloudzero/cloudzero-agent/app/storage/streaming"
	"github.com/cloudzero/cloudzero-agent/app/utils"
	"github.com/cloudzero/cloudzero-agent/app/utils/k8s"
)

// hasUsableConfig reports whether configFiles contains at least one non-empty
// path. The webhook server requires a real configuration file; an empty
// --config argument is rejected so the server fails loudly at startup rather
// than running with an empty destination (config.NewSettings would otherwise
// treat "no file read" as a valid empty config — see CP-45528).
func hasUsableConfig(configFiles []string) bool {
	for _, f := range configFiles {
		if strings.TrimSpace(f) != "" {
			return true
		}
	}
	return false
}

func main() {
	var configFiles config.Files
	var backfill bool
	var backfillNoWait bool
	flag.Var(&configFiles, "config", "Path to the configuration file(s)")
	flag.BoolVar(&backfill, "backfill", false, "Enable backfill mode")
	flag.BoolVar(&backfillNoWait, "backfill-no-wait", false, "Skip waiting for dependent services in backfill mode")
	flag.Parse()

	clock := &utils.Clock{}

	// The webhook server requires a real configuration file. Reject an empty or
	// whitespace-only --config path up front: config.NewSettings treats "no file
	// read" as a valid empty config for the disabled config-loader path
	// (CP-45528), so without this guard the server would start with an empty
	// destination and silently fail to deliver metrics instead of failing loudly
	// here. This runs before NewSettings and, unlike the old len()==0 check,
	// catches an explicitly empty --config "" (a non-empty slice of one "").
	if !hasUsableConfig(configFiles) {
		log.Fatal().Msg("No configuration files provided")
	}

	settings, err := config.NewSettings(configFiles...)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to load settings")
	}

	log.Info().
		Str("version", build.GetVersion()).
		Str("buildTime", build.Time).
		Str("rev", build.Rev).
		Str("tag", build.Tag).
		Str("author", build.AuthorName).
		Str("copyright", build.Copyright).
		Str("authorEmail", build.AuthorEmail).
		Str("chartsRepo", build.ChartsRepo).
		Str("platformEndpoint", settings.Destination).
		Interface("configFiles", configFiles).
		Msg("Starting CloudZero Webhook Server")

	// create a logger
	logger, err := logging.NewLogger(
		logging.WithLevel(settings.Logging.Level),
	)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to create the logger")
	}
	zerolog.DefaultContextLogger = logger

	// print settings on debug
	if logger.GetLevel() <= zerolog.DebugLevel {
		enc, err := json.MarshalIndent(settings, "", "  ") //nolint:govet // I actively and vehemently disagree with `shadowing` of `err` in golang
		if err != nil {
			logger.Fatal().Err(err).Msg("failed to encode the config")
		}
		fmt.Println(string(enc))
	}

	if backfill {
		log.Info().Msg("Starting backfill mode")
		streamStore := streaming.New(settings, clock)
		wd, err2 := webhook.NewWebhookFactory(streamStore, settings, clock)
		if err2 != nil {
			log.Fatal().Err(err2).Msg("failed to create webhook domain controller")
		}
		k8sClient, err2 := k8s.NewClient(settings.K8sClient.KubeConfig)
		if err2 != nil {
			log.Fatal().Err(err2).Msg("Failed to build k8s client")
		}
		enum := backfiller.NewKubernetesObjectEnumerator(k8sClient, wd, settings)
		if backfillNoWait {
			enum.DisableServiceWait()
		}
		if err2 = enum.Start(context.Background()); err2 != nil {
			log.Fatal().Err(err2).Msg("Failed to start Kubernetes object enumerator")
		}
		if err2 = streamStore.Flush(); err2 != nil {
			log.Fatal().Err(err2).Msg("failed to flush remaining backfill data")
		}
		return
	}

	// --- webhook server mode ---

	store, err := repo.NewInMemoryResourceRepository(clock)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to create in-memory resource repository")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// create remote metrics writer
	dataPusher := pusher.New(ctx, store, clock, settings)
	if err = dataPusher.Run(); err != nil {
		log.Fatal().Err(err).Msg("failed to start remote metrics writer") //nolint:gocritic // It's okay if the `defer cancel()` doesn't run since we're exiting.
	}
	defer func() {
		log.Ctx(ctx).Debug().Msg("Starting main shutdown process")
		if innerErr := dataPusher.Shutdown(); innerErr != nil {
			log.Err(innerErr).Msg("failed to flush data")
			os.Exit(1)
		}
	}()

	hk := housekeeper.New(ctx, store, clock, settings)
	if err = hk.Run(); err != nil {
		log.Fatal().Err(err).Msg("failed to start database housekeeper")
	}
	defer func() {
		if innerErr := hk.Shutdown(); innerErr != nil {
			log.Err(innerErr).Msg("failed to shut down database housekeeper")
		}
	}()

	wd, err := webhook.NewWebhookFactory(store, settings, clock)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to create webhook domain controller")
	}

	defer func() {
		if r := recover(); r != nil {
			logger.Panic().Interface("panic", r).Msg("application panicked, exiting")
		}
	}()

	mw := []server.Middleware{
		middleware.LoggingMiddlewareWrapper,
		middleware.PromHTTPMiddleware,
	}

	apis := []server.API{
		handlers.NewValidationWebhookAPI("/validate", wd),
		handlers.NewPromMetricsAPI("/metrics"),
	}
	if settings.Server.Profiling {
		apis = append(apis, handlers.NewProfilingAPI("/debug/pprof/"))
	}

	// Re-read the certificate from disk periodically. The init-cert job can
	// replace the Secret after this pod has loaded it, and the API server then
	// rejects the old certificate until the pod picks up the new one.
	reload := monitor.WithDurationReload(time.Minute)
	certs := monitor.WithCertificatesPaths(settings.Certificate.Cert, settings.Certificate.Key, "")
	verify := monitor.WithVerifyConnection()
	cb := monitor.WithOnReload(func(_ *tls.Config) {
		log.Ctx(ctx).Info().Msg("TLS certificate initialized")
	})
	listener := server.TLSListener(
		time.Duration(settings.Server.ReadTimeout),
		time.Duration(settings.Server.WriteTimeout),
		time.Duration(settings.Server.IdleTimeout),
		func() *tls.Config { return monitor.TLSConfig(reload, certs, verify, cb) },
	)

	log.Ctx(ctx).Info().Msg("Starting service")
	server.New(build.Version()).
		WithAddress(fmt.Sprintf(":%d", settings.Server.Port)).
		WithMiddleware(mw...).
		WithAPIs(apis...).
		WithListener(listener).
		Run(ctx)
	log.Ctx(ctx).Info().Msg("Server stopped")
}

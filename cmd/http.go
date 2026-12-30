// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	semconv "go.opentelemetry.io/otel/semconv/v1.40.0"
	"go.opentelemetry.io/otel/trace"
	"goa.design/clue/debug"
	goahttp "goa.design/goa/v3/http"

	querysvcsvr "github.com/linuxfoundation/lfx-v2-query-service/gen/http/query_svc/server"
	querysvc "github.com/linuxfoundation/lfx-v2-query-service/gen/query_svc"
	"github.com/linuxfoundation/lfx-v2-query-service/internal/middleware"
)

// handleHTTPServer starts configures and starts a HTTP server on the given
// URL. It shuts down the server if any error is received in the error channel.
func handleHTTPServer(ctx context.Context, host string, querySvcEndpoints *querysvc.Endpoints, wg *sync.WaitGroup, errc chan error, dbg bool) {

	// Provide the transport specific request decoder and response encoder.
	// The goa http package has built-in support for JSON, XML and gob.
	// Other encodings can be used by providing the corresponding functions,
	// see goa.design/implement/encoding.
	var (
		dec = goahttp.RequestDecoder
		enc = goahttp.ResponseEncoder
	)

	// Build the service HTTP request multiplexer and mount debug and profiler
	// endpoints in debug mode.
	var mux goahttp.MiddlewareMuxer
	{
		mux = goahttp.NewMuxer()

		// Register route-tagging middleware before any mounts so chi sees it
		// for all routes. Reads RoutePattern after next.ServeHTTP because chi
		// populates the pattern during routing (inside ServeHTTP), not before.
		mux.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() {
					rctx := chi.RouteContext(r.Context())
					if rctx != nil {
						routePattern := rctx.RoutePattern()
						if routePattern != "" {
							if labeler, ok := otelhttp.LabelerFromContext(r.Context()); ok {
								labeler.Add(semconv.HTTPRoute(routePattern))
							}
							span := trace.SpanFromContext(r.Context())
							span.SetAttributes(semconv.HTTPRoute(routePattern))
							span.SetName(r.Method + " " + routePattern)
						}
					}
				}()
				next.ServeHTTP(w, r)
			})
		})

		if dbg {
			// Mount pprof handlers for memory profiling under /debug/pprof.
			debug.MountPprofHandlers(debug.Adapt(mux))
			// Mount /debug endpoint to enable or disable debug logs at runtime.
			debug.MountDebugLogEnabler(debug.Adapt(mux))
		}
	}

	koDatapath := os.Getenv("KO_DATA_PATH")
	if koDatapath == "" {
		koDatapath = "./gen/http"
	}
	koHttpDir := http.Dir(koDatapath)
	// Wrap the endpoints with the transport specific layers. The generated
	// server packages contains code generated from the design which maps
	// the service input and output data structures to HTTP requests and
	// responses.
	var (
		querySvcServer *querysvcsvr.Server
	)
	{
		eh := errorHandler(ctx)
		querySvcServer = querysvcsvr.New(querySvcEndpoints, mux, dec, enc, eh, nil, koHttpDir, koHttpDir, koHttpDir, koHttpDir)
	}

	// Configure the mux.
	querysvcsvr.Mount(mux, querySvcServer)
	historyPath := querysvcsvr.QueryResourcesHistoryQuerySvcPath()

	// Error responses, including rejected anonymous requests, must not be
	// shared-cacheable either. Set the header before Goa writes any status.
	var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == historyPath {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		mux.ServeHTTP(w, r)
	})

	// Add RequestID middleware first
	handler = middleware.RequestIDMiddleware()(handler)

	if dbg {
		// Keep the pre-existing debug handler for other routes, but never
		// record a private history response or its sensitive query filters.
		plain := handler
		logged := debug.HTTP()(plain)
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == historyPath {
				plain.ServeHTTP(w, r)
				return
			}
			logged.ServeHTTP(w, r)
		})
	}
	// Wrap the handler with OpenTelemetry instrumentation
	handler = otelhttp.NewHandler(handler, "query-service",
		otelhttp.WithFilter(func(r *http.Request) bool {
			p := r.URL.Path
			// History tags may contain linked identifiers. Avoid exporting the
			// full query URL in an HTTP span until URL-attribute scrubbing is
			// installed at the instrumentation boundary.
			return p != querysvcsvr.LivezQuerySvcPath() && p != querysvcsvr.ReadyzQuerySvcPath() && p != historyPath
		}),
	)

	// Start HTTP server using default configuration, change the code to
	// configure the server as required by your service.
	srv := &http.Server{Addr: host, Handler: handler, ReadHeaderTimeout: time.Second * 60}
	for _, m := range querySvcServer.Mounts {
		slog.InfoContext(ctx, "HTTP endpoint mounted",
			"method", m.Method,
			"verb", m.Verb,
			"pattern", m.Pattern,
		)
	}

	(*wg).Add(1)
	go func() {
		defer (*wg).Done()

		// Start HTTP server in a separate goroutine.
		go func() {
			slog.InfoContext(ctx, "HTTP server listening", "bind_host", host)
			errc <- srv.ListenAndServe()
		}()

		<-ctx.Done()
		slog.InfoContext(ctx, "shutting down HTTP server", "bind_host", host)

		// Shutdown gracefully with a 30s timeout.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		err := srv.Shutdown(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "failed to shutdown HTTP server", "error", err)
		}
	}()
}

// errorHandler returns a function that writes and logs the given error.
// The function also writes and logs the error unique ID so that it's possible
// to correlate.
func errorHandler(logCtx context.Context) func(context.Context, http.ResponseWriter, error) {
	return func(ctx context.Context, w http.ResponseWriter, err error) {
		slog.ErrorContext(logCtx, "HTTP error occurred", "error", err)
	}
}

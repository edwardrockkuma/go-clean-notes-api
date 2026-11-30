package observability

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// unmatchedRoute is the route recorded for a request no route matched. It is
// a copy of httpx's unexported constant of the same name, so the access log
// and the spans and metrics use the same word.
const unmatchedRoute = "unmatched"

// Setup builds the TracerProvider (OTLP gRPC exporter, configured by the SDK's
// standard OTEL_EXPORTER_OTLP_* variables) and the MeterProvider (Prometheus
// exporter), installs both as the global providers, and returns the handler
// for GET /metrics and a shutdown that flushes and closes both.
//
// The globals are set only once everything was built, and otelhttp binds its
// meter when its middleware is constructed, so Setup must run before
// server.NewServer (docs/decisions.md D9). The metrics live in a registry of
// their own, not client_golang's default one. The handler speaks OpenMetrics
// when the scraper asks for it, which is the only format carrying exemplars.
func Setup(ctx context.Context, serviceName string) (metricsHandler http.Handler, shutdown func(context.Context) error, err error) {
	// WithAttributes comes last so serviceName wins over OTEL_SERVICE_NAME
	// and OTEL_RESOURCE_ATTRIBUTES.
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attribute.String("service.name", serviceName)),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("observability: build resource: %w", err)
	}

	// Endpoint and TLS come from OTEL_EXPORTER_OTLP_*; the gRPC connection is
	// made lazily, so no collector is needed to get this far.
	traceExp, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("observability: create OTLP trace exporter: %w", err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(traceExp), sdktrace.WithResource(res))

	reg := prometheus.NewRegistry()
	promExp, err := otelprom.New(otelprom.WithRegisterer(reg))
	if err != nil {
		return nil, nil, errors.Join(
			fmt.Errorf("observability: create Prometheus exporter: %w", err),
			tp.Shutdown(ctx),
		)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(promExp), sdkmetric.WithResource(res))

	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	// otelhttp takes the global propagator when it is constructed; the
	// default one drops an upstream traceparent.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	metricsHandler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true})
	shutdown = func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}
	return metricsHandler, shutdown, nil
}

// RouteTag names the request's span "<method> <route template>", sets the
// http.route span attribute and adds http.route to otelhttp's metric labels,
// all after next has returned (chi only knows the template by then). A
// request no route matched is recorded as "unmatched", so its span is named
// like "GET unmatched".
//
// It must sit inside otelhttp's middleware, which puts the span and the
// labeler in the context before calling it and reads the labeler after it
// returns. The middlewares between RouteTag and the router copy the request,
// so otelhttp never sees the r.Pattern chi writes; RouteTag is the only
// source of the route.
func RouteTag(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)

		route := unmatchedRoute
		if rc := chi.RouteContext(r.Context()); rc != nil {
			route = cmp.Or(rc.RoutePattern(), unmatchedRoute)
		}
		attr := attribute.String("http.route", route)

		span := trace.SpanFromContext(r.Context())
		span.SetName(r.Method + " " + route)
		span.SetAttributes(attr)
		if l, ok := otelhttp.LabelerFromContext(r.Context()); ok {
			l.Add(attr)
		}
	})
}

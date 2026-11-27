// Package bootstrap wires Lyrebird's dependencies and listeners into a
// running App. It is a standalone, testable Run/Shutdown pair — deliberately
// not inlined into cmd/lyrebird/main.go — so BDD scenarios can boot the
// server in-process against fabricated fixtures (e.g. a corrupted or
// wrong-key database file) and assert on the outcome (T066).
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/brienze1/lyrebird/internal/adapters/grpcplane"
	"github.com/brienze1/lyrebird/internal/adapters/httpadmin"
	"github.com/brienze1/lyrebird/internal/adapters/httpmw"
	"github.com/brienze1/lyrebird/internal/adapters/matcher"
	"github.com/brienze1/lyrebird/internal/adapters/mcp"
	"github.com/brienze1/lyrebird/internal/adapters/proxy"
	"github.com/brienze1/lyrebird/internal/adapters/scripting"
	"github.com/brienze1/lyrebird/internal/adapters/streamplane"
	"github.com/brienze1/lyrebird/internal/adapters/template"
	"github.com/brienze1/lyrebird/internal/domain"
	"github.com/brienze1/lyrebird/internal/infra/auth"
	"github.com/brienze1/lyrebird/internal/infra/clock"
	"github.com/brienze1/lyrebird/internal/infra/config"
	"github.com/brienze1/lyrebird/internal/infra/crypto"
	"github.com/brienze1/lyrebird/internal/infra/gc"
	"github.com/brienze1/lyrebird/internal/infra/idgen"
	"github.com/brienze1/lyrebird/internal/infra/mitmca"
	"github.com/brienze1/lyrebird/internal/infra/seeds"
	"github.com/brienze1/lyrebird/internal/infra/store"
	"github.com/brienze1/lyrebird/internal/infra/trafficqueue"
	"github.com/brienze1/lyrebird/internal/usecase"
)

// App holds every long-lived resource a running Lyrebird instance owns.
type App struct {
	Config    config.Config
	Sealer    crypto.Sealer
	Store     *store.Store
	Seeds     seeds.Seeds
	GC        *gc.Loop
	Readiness *httpadmin.Readiness

	dataListener    net.Listener
	controlListener net.Listener
	dataServer      *http.Server
	controlServer   *http.Server

	// grpcListener/grpcServer are nil unless cfg.GRPCPlaneAddr is set
	// (LYREBIRD_GRPC_PORT) — the plaintext-gRPC data plane is opt-in, so an
	// unconfigured port leaves this whole surface absent and every other path
	// provably unchanged (FR-010, constitution Principle V).
	grpcListener net.Listener
	grpcServer   *grpcplane.Server

	// streamListener/streamServer are nil unless cfg.StreamPlaneAddr is set
	// (LYREBIRD_STREAM_PORT) — the byte-stream data plane is opt-in on
	// exactly the same terms as the gRPC one, so an unconfigured port leaves
	// this whole surface absent and every other path provably unchanged
	// (003's FR-026, constitution Principle V).
	streamListener net.Listener
	streamServer   *streamplane.Server

	// cancelServerCtx cancels the context threaded into proxy.NewHandler
	// (which a FaultTimeout hang is bound to — see fault.go's serveFault
	// doc comment). Owned and canceled here, not left to whatever context
	// the caller of Run happened to pass in, so Shutdown alone is always
	// sufficient to release an in-flight timeout-fault connection —
	// otherwise that guarantee would silently depend on caller discipline
	// invisible at this call site (e.g. cmd/lyrebird/main.go's run() only
	// works today because it happens to reuse one ctx variable for both
	// bootstrap.Run and its own shutdown trigger).
	cancelServerCtx context.CancelFunc

	// recorder is the HTTP data plane's record queue (FR-002): drained after
	// every server has stopped and before the store closes.
	recorder *trafficqueue.Queue
}

// core is every long-lived resource and use-case shared by both HTTP (Run)
// and stdio (RunStdio) modes — built exactly once so tool registration and
// use-case wiring can never drift between the two MCP transports
// (constitution Principle II).
type core struct {
	sealer crypto.Sealer
	store  *store.Store
	seeds  seeds.Seeds
	gcLoop *gc.Loop

	setUpstreamUC     *usecase.SetUpstream
	listUpstreamsUC   *usecase.ListUpstreams
	recordTrafficUC   *usecase.RecordTraffic
	queueTrafficUC    *usecase.QueueTraffic
	recorder          *trafficqueue.Queue
	listTrafficUC     *usecase.ListTraffic
	getTrafficUC      *usecase.GetTraffic
	clearTrafficUC    *usecase.ClearTraffic
	matchRequestUC    *usecase.MatchRequest
	matchTestUC       *usecase.MatchTest
	mockCRUDUC        *usecase.MockCRUD
	resetUC           *usecase.Reset
	metricsUC         *usecase.Metrics
	recorderStatsUC   *usecase.GetRecorderStats
	promoteTrafficUC  *usecase.PromoteTraffic
	createSpaceUC     *usecase.CreateSpace
	listSpacesUC      *usecase.ListSpaces
	deleteSpaceUC     *usecase.DeleteSpace
	exportSeedsUC     *usecase.ExportSeeds
	importSeedsUC     *usecase.ImportSeeds
	endpointsUC       *usecase.Endpoints
	emitFrameUC       *usecase.EmitFrame
	cadencePauseUC    *usecase.CadencePause
	cadenceOverrideUC *usecase.CadenceOverride

	// streamRegistry is nil unless cfg.StreamPlaneAddr is set. It is built
	// here rather than inside the stream server because the reset and
	// emit_frame use cases need the SAME instance the listener serves from,
	// and both are constructed before any listener is bound.
	streamRegistry *streamplane.Registry
	templater      usecase.Templater
	scriptEngine   *scripting.Engine

	// mitmCA and getMITMCACertUC are nil unless cfg.MITMEnabled — see
	// buildCore's construction below and constitution Principle V (a
	// security-adjacent feature's surface only appears once explicitly
	// turned on).
	mitmCA          *mitmca.CA
	getMITMCACertUC *usecase.GetMITMCACert

	// authIssuer and issueTokenUC are nil unless cfg.AuthEnabled() (see
	// buildCore) — never box a nil authIssuer unconditionally into httpmw.Auth.
	authIssuer   *auth.Issuer
	issueTokenUC *usecase.IssueToken

	mcpServer *sdkmcp.Server
}

// buildCore resolves the at-rest key, opens the store, loads seeds, starts
// the GC loop, and constructs every use-case plus the one MCP server both
// Run and RunStdio need. It never fails on a missing, empty, wrong-key, or
// corrupt database file (FR-029) — only a genuine infrastructure failure
// (e.g. disk permissions) returns an error here.
func buildCore(ctx context.Context, cfg config.Config, log *slog.Logger) (*core, error) {
	key, source, err := crypto.ResolveKey(cfg.DataKeyB64)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: resolve key: %w", err)
	}
	log.Info("at-rest encryption key initialized", "source", string(source))

	sealer, err := crypto.New(key)
	for i := range key {
		key[i] = 0
	}
	if err != nil {
		return nil, fmt.Errorf("bootstrap: crypto: %w", err)
	}

	st, err := store.Open(ctx, cfg.DBPath, sealer, log)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: store: %w", err)
	}

	scriptEngine := scripting.New(cfg.ScriptTimeout)

	sd, err := seeds.Load(cfg.SeedDir, scriptEngine)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("bootstrap: seeds: %w", err)
	}
	log.Info("seeds loaded",
		"partitions", len(sd.Partitions), "mocks", len(sd.Mocks), "upstreams", len(sd.Upstreams),
		"endpoints", len(sd.Endpoints))

	gcLoop := gc.New(cfg.GCInterval, cfg.TrafficTTL, st, clock.System{}, log)
	gcLoop.Start(ctx)

	setUpstreamUC := usecase.NewSetUpstream(st)
	listUpstreamsUC := usecase.NewListUpstreams(st, sd)
	recordTrafficUC := usecase.NewRecordTraffic(st, clock.System{}, idgen.UUID{})
	// The HTTP data plane records through a bounded queue drained by one
	// retrying writer, so a slow store neither holds a response open nor
	// costs a record. The gRPC and byte-stream planes keep recording
	// synchronously: a cadence ticks every few milliseconds, and pushing
	// those ticks through this queue would turn store pressure into the
	// very drops the queue exists to stop.
	recorder := trafficqueue.New(st, trafficqueue.Options{
		Capacity: cfg.RecordQueueSize, MaxBytes: cfg.RecordQueueBytes,
	}, log)
	queueTrafficUC := usecase.NewQueueTraffic(recordTrafficUC, recorder)
	recorderStatsUC := usecase.NewGetRecorderStats(recorder)
	listTrafficUC := usecase.NewListTraffic(st)
	getTrafficUC := usecase.NewGetTraffic(st)
	// Clearing traffic, by itself or as part of a reset, and deleting a
	// space first wait for the records queued before them — a record served
	// before a clear must not land after it.
	clearingTraffic := recorder.GuardTraffic(st)
	clearTrafficUC := usecase.NewClearTraffic(clearingTraffic)

	// Built before the use cases that consume it, and only when the
	// byte-stream plane is enabled: a nil registry is what makes every
	// stream-aware use case behave exactly as it did before this feature
	// (003's FR-026). Deliberately NOT boxed into the interface when nil —
	// a typed-nil interface would defeat every nil check downstream.
	var streamRegistry *streamplane.Registry
	var connRegistry usecase.ConnectionRegistry
	if cfg.StreamPlaneAddr != "" {
		streamRegistry = streamplane.NewRegistry()
		connRegistry = streamRegistry
	}

	matchEval := matcher.New()
	templater := template.New()
	matchRequestUC := usecase.NewMatchRequest(st, sd, matchEval, scriptEngine, st)
	matchTestUC := usecase.NewMatchTest(st, sd, matchEval, templater, st)
	mockCRUDUC := usecase.NewMockCRUD(st, sd, matchEval, scriptEngine, idgen.UUID{}, clock.System{}, st)
	// Built unconditionally, same as matchRequestUC: it costs nothing when
	// the byte-stream plane is disabled (cfg.StreamPlaneAddr == ""), since
	// nothing ever calls it in that case — only streamplane.Deps.Cadence
	// below is conditional on the plane actually listening.
	cadenceOverrideUC := usecase.NewCadenceOverride(st, sd, matchEval)
	endpointsUC := usecase.NewEndpoints(st, sd, connRegistry, clock.System{})
	emitFrameUC := usecase.NewEmitFrame(endpointsUC, connRegistry)
	cadencePauseUC := usecase.NewCadencePause(endpointsUC, connRegistry)
	resetUC := usecase.NewReset(st, clearingTraffic, st, st, connRegistry)
	metricsUC := usecase.NewMetrics(st, clock.System{})
	promoteTrafficUC := usecase.NewPromoteTraffic(st, mockCRUDUC)
	createSpaceUC := usecase.NewCreateSpace(st, clock.System{})
	listSpacesUC := usecase.NewListSpaces(st)
	deleteSpaceUC := usecase.NewDeleteSpace(recorder.GuardPartitions(st))
	exportSeedsUC := usecase.NewExportSeeds(listUpstreamsUC, mockCRUDUC, endpointsUC)
	importSeedsUC := usecase.NewImportSeeds(setUpstreamUC, mockCRUDUC, endpointsUC)

	// The default space is always implicitly active (every request/mock/
	// upstream falls back to it) and can never be deleted, so it's
	// registered here rather than left invisible to list_spaces until
	// something explicitly calls create_space for it.
	if _, err := createSpaceUC.Execute(ctx, domain.Partition{ID: domain.DefaultPartitionID}); err != nil {
		drainRecorder(recorder)
		gcLoop.Stop()
		_ = st.Close()
		return nil, fmt.Errorf("bootstrap: register default space: %w", err)
	}

	var mitmCA *mitmca.CA
	var getMITMCACertUC *usecase.GetMITMCACert
	if cfg.MITMEnabled {
		if cfg.MITMCACertFile != "" {
			mitmCA, err = mitmca.LoadFromFiles(cfg.MITMCACertFile, cfg.MITMCAKeyFile, sealer)
		} else {
			mitmCA, err = mitmca.Generate(sealer)
		}
		if err != nil {
			drainRecorder(recorder)
			gcLoop.Stop()
			_ = st.Close()
			return nil, fmt.Errorf("bootstrap: mitm ca: %w", err)
		}
		getMITMCACertUC = usecase.NewGetMITMCACert(mitmCA)
	}

	var authIssuer *auth.Issuer
	var issueTokenUC *usecase.IssueToken
	if cfg.AuthEnabled() {
		authIssuer = auth.NewIssuer(cfg.AuthKeys, cfg.TokenTTL, clock.System{})
		issueTokenUC = usecase.NewIssueToken(cfg.AuthKeys, authIssuer)
	}

	mcpServer := mcp.New(mcp.Deps{
		DefaultSpace:   cfg.DefaultSpace,
		MockCRUD:       mockCRUDUC,
		Reset:          resetUC,
		MatchTest:      matchTestUC,
		SetUpstream:    setUpstreamUC,
		ListUpstreams:  listUpstreamsUC,
		ListTraffic:    listTrafficUC,
		GetTraffic:     getTrafficUC,
		ClearTraffic:   clearTrafficUC,
		Metrics:        metricsUC,
		RecorderStats:  recorderStatsUC,
		PromoteTraffic: promoteTrafficUC,
		CreateSpace:    createSpaceUC,
		ListSpaces:     listSpacesUC,
		DeleteSpace:    deleteSpaceUC,
		ExportSeeds:    exportSeedsUC,
		ImportSeeds:    importSeedsUC,
		Endpoints:      endpointsUC,
		EmitFrame:      emitFrameUC,
		CadencePause:   cadencePauseUC,
		GetMITMCACert:  getMITMCACertUC,
	})

	return &core{
		sealer: sealer, store: st, seeds: sd, gcLoop: gcLoop,
		setUpstreamUC: setUpstreamUC, listUpstreamsUC: listUpstreamsUC,
		recordTrafficUC: recordTrafficUC, queueTrafficUC: queueTrafficUC, recorder: recorder,
		recorderStatsUC: recorderStatsUC, listTrafficUC: listTrafficUC, getTrafficUC: getTrafficUC,
		clearTrafficUC: clearTrafficUC, matchRequestUC: matchRequestUC, matchTestUC: matchTestUC,
		mockCRUDUC: mockCRUDUC, resetUC: resetUC, metricsUC: metricsUC, promoteTrafficUC: promoteTrafficUC,
		createSpaceUC: createSpaceUC, listSpacesUC: listSpacesUC, deleteSpaceUC: deleteSpaceUC,
		exportSeedsUC: exportSeedsUC, importSeedsUC: importSeedsUC,
		endpointsUC: endpointsUC, emitFrameUC: emitFrameUC, cadencePauseUC: cadencePauseUC, cadenceOverrideUC: cadenceOverrideUC, streamRegistry: streamRegistry,
		templater: templater, scriptEngine: scriptEngine,
		mitmCA: mitmCA, getMITMCACertUC: getMITMCACertUC,
		authIssuer: authIssuer, issueTokenUC: issueTokenUC,
		mcpServer: mcpServer,
	}, nil
}

// recorderDrainTimeout bounds how long a failed startup or a stdio exit
// waits for queued records to reach the store before giving up on them.
const recorderDrainTimeout = 10 * time.Second

// drainRecorder closes q, writing what it holds within recorderDrainTimeout.
func drainRecorder(q *trafficqueue.Queue) {
	ctx, cancel := context.WithTimeout(context.Background(), recorderDrainTimeout)
	defer cancel()
	_ = q.Close(ctx)
}

func (c *core) closeRecorder() { drainRecorder(c.recorder) }

// Run builds the core, then starts the data-plane and control-plane HTTP
// listeners (Admin REST + the MCP Streamable HTTP handler, both on the
// control plane). The data plane is intentionally never authenticated
// (FR-030).
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) (*App, error) {
	c, err := buildCore(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	readiness := &httpadmin.Readiness{}
	partitionMW := httpmw.Partition(cfg.DefaultSpace)

	controlMux := http.NewServeMux()
	controlMux.HandleFunc("GET /__lyrebird/healthz", httpadmin.Healthz)
	controlMux.HandleFunc("GET /__lyrebird/readyz", httpadmin.Readyz(readiness))
	controlMux.HandleFunc("GET /__lyrebird/upstreams", httpadmin.ListUpstreams(c.listUpstreamsUC))
	controlMux.HandleFunc("POST /__lyrebird/upstreams", httpadmin.SetUpstream(c.setUpstreamUC))
	controlMux.HandleFunc("GET /__lyrebird/traffic", httpadmin.ListTraffic(c.listTrafficUC))
	controlMux.HandleFunc("GET /__lyrebird/traffic/{id}", httpadmin.GetTraffic(c.getTrafficUC))
	controlMux.HandleFunc("GET /__lyrebird/recorder", httpadmin.RecorderStats(c.recorderStatsUC))
	controlMux.HandleFunc("POST /__lyrebird/traffic/{id}/promote", httpadmin.PromoteTraffic(c.promoteTrafficUC))
	controlMux.HandleFunc("GET /__lyrebird/mocks", httpadmin.ListMocks(c.mockCRUDUC))
	controlMux.HandleFunc("POST /__lyrebird/mocks", httpadmin.CreateMock(c.mockCRUDUC))
	controlMux.HandleFunc("GET /__lyrebird/mocks/{id}", httpadmin.GetMock(c.mockCRUDUC))
	controlMux.HandleFunc("PUT /__lyrebird/mocks/{id}", httpadmin.UpdateMock(c.mockCRUDUC))
	controlMux.HandleFunc("DELETE /__lyrebird/mocks/{id}", httpadmin.DeleteMock(c.mockCRUDUC))
	controlMux.HandleFunc("POST /__lyrebird/match-test", httpadmin.MatchTest(c.matchTestUC))
	controlMux.HandleFunc("POST /__lyrebird/reset", httpadmin.Reset(c.resetUC))
	controlMux.HandleFunc("GET /__lyrebird/spaces", httpadmin.ListSpaces(c.listSpacesUC))
	controlMux.HandleFunc("POST /__lyrebird/spaces", httpadmin.CreateSpace(c.createSpaceUC))
	controlMux.HandleFunc("DELETE /__lyrebird/spaces/{id}", httpadmin.DeleteSpace(c.deleteSpaceUC))
	if c.getMITMCACertUC != nil {
		controlMux.HandleFunc("GET /__lyrebird/mitm/ca-cert", httpadmin.GetMITMCACert(c.getMITMCACertUC))
	}
	if c.issueTokenUC != nil {
		controlMux.HandleFunc("POST /__lyrebird/auth/token", httpadmin.IssueToken(c.issueTokenUC))
	}
	controlMux.HandleFunc("GET /__lyrebird/examples", httpadmin.ListExamples)
	controlMux.HandleFunc("GET /__lyrebird/examples/{id}", httpadmin.GetExample)
	controlMux.HandleFunc("GET /__lyrebird/stream/endpoints", httpadmin.ListEndpoints(c.endpointsUC))
	controlMux.HandleFunc("POST /__lyrebird/stream/endpoints", httpadmin.CreateEndpoint(c.endpointsUC))
	// {name...} (Go 1.22 ServeMux's trailing wildcard), not {name}: an
	// endpoint name may itself contain "/" (a namespaced family like
	// "cb5/spp" — usecase.validateEndpoint allows it), and a single-segment
	// wildcard would truncate the captured name at the first slash.
	controlMux.HandleFunc("DELETE /__lyrebird/stream/endpoints/{name...}", httpadmin.DeleteEndpoint(c.endpointsUC))
	controlMux.HandleFunc("POST /__lyrebird/stream/emit", httpadmin.EmitFrame(c.emitFrameUC))
	controlMux.HandleFunc("POST /__lyrebird/stream/pause", httpadmin.PauseCadence(c.cadencePauseUC))
	controlMux.HandleFunc("POST /__lyrebird/stream/resume", httpadmin.ResumeCadence(c.cadencePauseUC))
	controlMux.HandleFunc("GET /__lyrebird/export", httpadmin.ExportConfig(c.exportSeedsUC))
	controlMux.HandleFunc("POST /__lyrebird/import", httpadmin.ImportConfig(c.importSeedsUC))
	controlMux.Handle("/mcp", mcp.Handler(c.mcpServer))

	// serverCtx (not the raw ctx Run was called with) is what a FaultTimeout
	// hang binds to — owned and canceled by App.Shutdown itself, so
	// Shutdown alone is always sufficient to release an in-flight
	// timeout-fault connection, regardless of whether/when the caller's own
	// ctx gets canceled.
	serverCtx, cancelServerCtx := context.WithCancel(ctx)

	proxyEngine := proxy.NewEngine(cfg.UpstreamTimeout, c.scriptEngine, log)
	// c.mitmCA is only ever passed through when non-nil: a nil *mitmca.CA
	// boxed directly into NewHandler's mitmCA interface parameter would
	// produce a non-nil interface wrapping a nil pointer (Go's classic
	// typed-nil-interface footgun), silently defeating serveConnect's
	// `h.mitmCA == nil` disabled-check and panicking on the first CONNECT
	// instead of returning 501.
	var dataHandler *proxy.Handler
	if c.mitmCA != nil {
		dataHandler = proxy.NewHandler(
			serverCtx,
			c.listUpstreamsUC, c.queueTrafficUC, c.matchRequestUC, c.templater, c.scriptEngine, c.store,
			proxyEngine, cfg.BodyCapBytes, clock.System{}, log, cfg.AllowProxyHosts, c.mitmCA,
		)
	} else {
		dataHandler = proxy.NewHandler(
			serverCtx,
			c.listUpstreamsUC, c.queueTrafficUC, c.matchRequestUC, c.templater, c.scriptEngine, c.store,
			proxyEngine, cfg.BodyCapBytes, clock.System{}, log, cfg.AllowProxyHosts, nil,
		)
	}
	var lc net.ListenConfig
	dataLn, err := lc.Listen(ctx, "tcp", cfg.DataPlaneAddr)
	if err != nil {
		cancelServerCtx()
		c.closeRecorder()
		c.gcLoop.Stop()
		_ = c.store.Close()
		return nil, fmt.Errorf("bootstrap: listen data plane: %w", err)
	}
	controlLn, err := lc.Listen(ctx, "tcp", cfg.ControlPlaneAddr)
	if err != nil {
		cancelServerCtx()
		_ = dataLn.Close()
		c.closeRecorder()
		c.gcLoop.Stop()
		_ = c.store.Close()
		return nil, fmt.Errorf("bootstrap: listen control plane: %w", err)
	}

	// Opt-in plaintext-gRPC data plane. Bound only when configured; wired to
	// the SAME match + record use cases as the HTTP data plane, and never
	// authenticated (FR-011). A bind failure here tears down what we've
	// already opened, exactly like the two listeners above.
	var grpcSrv *grpcplane.Server
	var grpcLn net.Listener
	if cfg.GRPCPlaneAddr != "" {
		grpcLn, err = lc.Listen(ctx, "tcp", cfg.GRPCPlaneAddr)
		if err != nil {
			cancelServerCtx()
			_ = dataLn.Close()
			_ = controlLn.Close()
			c.closeRecorder()
			c.gcLoop.Stop()
			_ = c.store.Close()
			return nil, fmt.Errorf("bootstrap: listen grpc plane: %w", err)
		}
		grpcSrv = grpcplane.New(grpcplane.Deps{
			Match:        c.matchRequestUC,
			Record:       c.recordTrafficUC,
			DefaultSpace: cfg.DefaultSpace,
			BodyCapBytes: cfg.BodyCapBytes,
			Clock:        clock.System{},
			Log:          log,
		})
	}

	// Opt-in byte-stream data plane. Bound only when configured; wired to the
	// SAME match + record use cases as the other two planes, and never
	// authenticated. A bind failure tears down what we've already opened,
	// exactly like the listeners above.
	var streamSrv *streamplane.Server
	var streamLn net.Listener
	if cfg.StreamPlaneAddr != "" {
		streamLn, err = lc.Listen(ctx, "tcp", cfg.StreamPlaneAddr)
		if err != nil {
			cancelServerCtx()
			_ = dataLn.Close()
			_ = controlLn.Close()
			if grpcLn != nil {
				_ = grpcLn.Close()
			}
			c.closeRecorder()
			c.gcLoop.Stop()
			_ = c.store.Close()
			return nil, fmt.Errorf("bootstrap: listen stream plane: %w", err)
		}
		streamSrv = streamplane.New(streamplane.Deps{
			Match:     c.matchRequestUC,
			Record:    c.recordTrafficUC,
			Endpoints: c.endpointsUC,
			Cadence:   c.cadenceOverrideUC,
			// Bounds each cadence's own tick records (cb5/gps ticks every
			// 2ms); every other record keeps the traffic TTL.
			PruneCadence:       c.store,
			CadenceTrafficKeep: cfg.StreamCadenceTrafficKeep,
			// The SAME registry the emit_frame and reset use cases hold, so
			// an injection reaches the connection this listener is serving
			// and a reset closes it.
			Registry:     c.streamRegistry,
			Templater:    c.templater,
			Script:       c.scriptEngine,
			DefaultSpace: cfg.DefaultSpace,
			BodyCapBytes: cfg.BodyCapBytes,
			Clock:        clock.System{},
			Log:          log,
		})
	}

	// The data plane is served by dataHandler directly, not via an
	// http.ServeMux: ServeMux's pattern matching requires the request
	// path to start with "/", but a CONNECT request's authority-form
	// target ("host:port") parses to an empty r.URL.Path — a mux route
	// would 404 it before ServeHTTP (and therefore serveConnect) ever ran.
	dataSrv := &http.Server{Handler: partitionMW(dataHandler)}

	controlHandler := partitionMW(controlMux)
	if cfg.AuthEnabled() {
		controlHandler = httpmw.Auth(c.authIssuer,
			"/__lyrebird/healthz", "/__lyrebird/readyz", "/__lyrebird/auth/token",
		)(controlHandler)
	}
	controlSrv := &http.Server{Handler: controlHandler}

	go func() {
		if err := dataSrv.Serve(dataLn); err != nil && err != http.ErrServerClosed {
			log.Error("data-plane server error", "err", err)
		}
	}()
	go func() {
		if err := controlSrv.Serve(controlLn); err != nil && err != http.ErrServerClosed {
			log.Error("control-plane server error", "err", err)
		}
	}()
	if grpcSrv != nil {
		go func() {
			// grpc.Server.Serve returns nil on GracefulStop; any other error
			// is a genuine listener failure worth logging.
			if err := grpcSrv.Serve(grpcLn); err != nil {
				log.Error("grpc-plane server error", "err", err)
			}
		}()
	}
	if streamSrv != nil {
		go func() {
			// Serve returns nil on Shutdown, matching grpc.Server.Serve's
			// contract so both listeners are treated identically here.
			if err := streamSrv.Serve(streamLn); err != nil {
				log.Error("stream-plane server error", "err", err)
			}
		}()
	}

	// Every step that determines correctness (key, store, seeds) has
	// succeeded — flip readiness now.
	readiness.MarkReady()

	log.Info("lyrebird started",
		"data_addr", dataLn.Addr().String(), "control_addr", controlLn.Addr().String())

	return &App{
		Config:          cfg,
		Sealer:          c.sealer,
		Store:           c.store,
		Seeds:           c.seeds,
		GC:              c.gcLoop,
		Readiness:       readiness,
		dataListener:    dataLn,
		controlListener: controlLn,
		dataServer:      dataSrv,
		controlServer:   controlSrv,
		grpcListener:    grpcLn,
		grpcServer:      grpcSrv,
		streamListener:  streamLn,
		streamServer:    streamSrv,
		cancelServerCtx: cancelServerCtx,
		recorder:        c.recorder,
	}, nil
}

// RunStdio builds the core and serves MCP over stdin/stdout only — no HTTP
// listeners are bound. Mutually exclusive with Run in the same process
// invocation (contracts/mcp-tools.md's "stdio (local)" transport mode);
// cmd/lyrebird/main.go picks one or the other based on cfg.MCPStdio. Blocks
// until ctx is done or the stdio transport closes.
func RunStdio(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	c, err := buildCore(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer func() {
		c.closeRecorder()
		c.gcLoop.Stop()
		_ = c.store.Close()
	}()
	return mcp.RunStdio(ctx, c.mcpServer)
}

// ControlAddr returns the actual address the control-plane listener is bound
// to (useful in tests that bind to ":0" for an ephemeral port).
func (a *App) ControlAddr() string { return a.controlListener.Addr().String() }

// DataAddr returns the actual address the data-plane listener is bound to.
func (a *App) DataAddr() string { return a.dataListener.Addr().String() }

// GRPCAddr returns the actual address the gRPC data-plane listener is bound
// to, or "" when the gRPC plane is not enabled — useful in tests that bind to
// ":0" for an ephemeral port.
func (a *App) GRPCAddr() string {
	if a.grpcListener == nil {
		return ""
	}
	return a.grpcListener.Addr().String()
}

// StreamAddr returns the actual address the byte-stream data-plane listener
// is bound to, or "" when the plane is not enabled — useful in tests that
// bind to ":0" for an ephemeral port.
func (a *App) StreamAddr() string {
	if a.streamListener == nil {
		return ""
	}
	return a.streamListener.Addr().String()
}

// Shutdown stops the GC loop, then both HTTP servers, and closes the store.
// Canceling cancelServerCtx first releases any in-flight FaultTimeout
// hijacked connection (see serveFault's doc comment) — Shutdown alone is
// sufficient for that, independent of whatever context Run's original
// caller happens to manage on its own.
//
// The two servers' Shutdown calls are launched concurrently (each a
// goroutine, not sequential arguments) so they genuinely share the 10s
// drain budget in parallel rather than one stealing it from the other:
// Go evaluates function-call arguments left-to-right before invoking the
// function, so passing them directly as errors.Join(a.controlServer.
// Shutdown(shCtx), a.dataServer.Shutdown(shCtx), ...) would run
// controlServer's shutdown to completion (or until shCtx expires) BEFORE
// dataServer's shutdown even starts — leaving it with whatever sliver of
// shCtx's shared deadline remains. A slow control-plane drain could then
// starve the data-plane shutdown, which would return early (context
// deadline exceeded) without its in-flight connections actually having
// finished draining — and Store.Close() below would run regardless,
// closing the store out from under a still-in-flight data-plane handler.
// Waiting for both goroutines (wg.Wait()) before closing the store ensures
// the store is only closed once both shutdown attempts have genuinely
// completed.
func (a *App) Shutdown(ctx context.Context) error {
	if a.cancelServerCtx != nil {
		a.cancelServerCtx()
	}
	a.GC.Stop()
	shCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var controlErr, dataErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		controlErr = a.controlServer.Shutdown(shCtx)
	}()
	go func() {
		defer wg.Done()
		dataErr = a.dataServer.Shutdown(shCtx)
	}()
	// The gRPC server (when configured) drains concurrently too. GracefulStop
	// has no context/deadline of its own; it returns once in-flight calls
	// finish, and its Serve goroutine closes grpcListener on the way out.
	if a.grpcServer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.grpcServer.GracefulStop()
		}()
	}
	// The byte-stream server drains alongside them: it stops accepting,
	// drops every live connection (which stops their cadences) and waits for
	// its in-flight frame handlers, so no goroutine outlives Shutdown.
	if a.streamServer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.streamServer.Shutdown()
		}()
	}
	wg.Wait()

	// Every plane has stopped, so nothing enqueues any more: drain what is
	// queued into the store before closing it, within what is left of the
	// shutdown budget.
	var recorderErr error
	if a.recorder != nil {
		recorderErr = a.recorder.Close(shCtx)
	}

	return errors.Join(controlErr, dataErr, recorderErr, a.Store.Close())
}

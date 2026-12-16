// Package pgpb provides PostgreSQL support for PocketBase.
//
// Usage:
//
//	app := pgpb.NewWithPostgres("postgres://user:pass@localhost:5432?sslmode=disable")
//	if err := app.Start(); err != nil {
//		log.Fatal(err)
//	}
package pgpb

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
)

const (
	DefaultDataMaxOpenConns = 70
	DefaultDataMaxIdleConns = 15
	DefaultAuxMaxOpenConns  = 20
	DefaultAuxMaxIdleConns  = 3

	// Side pools the overlay opens next to PocketBase's own two.
	DefaultBridgeMaxOpenConns         = 5
	DefaultBackupLockMaxOpenConns     = 2
	DefaultTempKVMaxOpenConns         = 3
	DefaultAdminElevationMaxOpenConns = 3

	// bridgeListenConns is the number of dedicated LISTEN connections the
	// bridge keeps (shared channel, direct channel, cache invalidation).
	bridgeListenConns = 3

	// startupExtraConns covers the short-lived connections a start opens
	// outside the pools: the function-shim connection and the admin
	// connection that creates a missing database. They never overlap with
	// each other, so one is enough.
	startupExtraConns = 1
)

// Option configures the PostgreSQL PocketBase instance.
type Option func(*pgConfig)

type pgConfig struct {
	dataMaxOpenConns int
	dataMaxIdleConns int
	auxMaxOpenConns  int
	auxMaxIdleConns  int
	dataDBName       string
	auxDBName        string
	schema           string
	schemaSet        bool
	logTenant        string
	enableBridge     bool
	pbConfig         pocketbase.Config

	bridgeMaxOpenConns         int
	backupLockMaxOpenConns     int
	tempKVMaxOpenConns         int
	adminElevationMaxOpenConns int

	// pools holds the pool sizes passed with WithPoolSizes (zero = not set).
	pools PoolSizes

	// bridge LISTEN timing (zero = defaults); tests shorten or lengthen them
	listenReconnectDelay time.Duration
	listenPingInterval   time.Duration
}

// withListenTiming sets the bridge's reconnect delay and ping interval.
func withListenTiming(reconnectDelay, pingInterval time.Duration) Option {
	return func(c *pgConfig) {
		c.listenReconnectDelay = reconnectDelay
		c.listenPingInterval = pingInterval
	}
}

func defaultPgConfig() pgConfig {
	return pgConfig{
		dataMaxOpenConns: DefaultDataMaxOpenConns,
		dataMaxIdleConns: DefaultDataMaxIdleConns,
		auxMaxOpenConns:  DefaultAuxMaxOpenConns,
		auxMaxIdleConns:  DefaultAuxMaxIdleConns,
		dataDBName:       "pb_data",
		auxDBName:        "pb_auxiliary",
		schema:           os.Getenv("PGPB_SCHEMA"),
		logTenant:        os.Getenv("PGPB_LOG_TENANT"),

		bridgeMaxOpenConns:         DefaultBridgeMaxOpenConns,
		backupLockMaxOpenConns:     DefaultBackupLockMaxOpenConns,
		tempKVMaxOpenConns:         DefaultTempKVMaxOpenConns,
		adminElevationMaxOpenConns: DefaultAdminElevationMaxOpenConns,
	}
}

// PoolSizes sets the maximum number of open (and, for the two PocketBase
// pools, idle) connections of every pool one instance opens. A zero field
// keeps its default.
type PoolSizes struct {
	DataMaxOpen int // PocketBase data pool (default 70)
	DataMaxIdle int // default 15
	AuxMaxOpen  int // PocketBase auxiliary pool (logs; default 20)
	AuxMaxIdle  int // default 3

	Bridge         int // bridge statements, only with WithBridge (default 5)
	BackupLock     int // backup/restore advisory lock (default 2)
	TempKV         int // cross-replica temporary key-value store (default 3)
	AdminElevation int // PGPB_ADMIN_EMAILS elevation (default 3)
}

// WithPoolSizes sets the pool sizes. It takes precedence over the
// DataMaxOpenConns/DataMaxIdleConns/AuxMaxOpenConns/AuxMaxIdleConns of a
// pocketbase.Config passed with WithPocketBaseConfig; fields left at zero
// fall back to that config and then to the defaults.
//
// Every pool opens connections lazily, so a pool that is never used (for
// example the admin-elevation pool when PGPB_ADMIN_EMAILS is unset) opens none.
// MaxConnections returns the ceiling for one instance.
func WithPoolSizes(p PoolSizes) Option {
	return func(c *pgConfig) { c.pools = p }
}

// resolvePools applies, in order of precedence, WithPoolSizes, the caller's
// pocketbase.Config and the defaults.
func (c *pgConfig) resolvePools() {
	pick := func(dst *int, values ...int) {
		for _, v := range values {
			if v > 0 {
				*dst = v
				return
			}
		}
	}

	pick(&c.dataMaxOpenConns, c.pools.DataMaxOpen, c.pbConfig.DataMaxOpenConns)
	pick(&c.dataMaxIdleConns, c.pools.DataMaxIdle, c.pbConfig.DataMaxIdleConns)
	pick(&c.auxMaxOpenConns, c.pools.AuxMaxOpen, c.pbConfig.AuxMaxOpenConns)
	pick(&c.auxMaxIdleConns, c.pools.AuxMaxIdle, c.pbConfig.AuxMaxIdleConns)
	pick(&c.bridgeMaxOpenConns, c.pools.Bridge)
	pick(&c.backupLockMaxOpenConns, c.pools.BackupLock)
	pick(&c.tempKVMaxOpenConns, c.pools.TempKV)
	pick(&c.adminElevationMaxOpenConns, c.pools.AdminElevation)

	// an idle limit above the open limit is meaningless; database/sql lowers
	// it too, keep the numbers we log honest
	c.dataMaxIdleConns = min(c.dataMaxIdleConns, c.dataMaxOpenConns)
	c.auxMaxIdleConns = min(c.auxMaxIdleConns, c.auxMaxOpenConns)
}

// maxConnections is the connection formula of one instance:
//
//	data + aux + backupLock + tempKV + adminElevation
//	  + (bridge + 3 LISTEN connections, only with WithBridge)
//	  + 1 short-lived connection during start
func (c *pgConfig) maxConnections() int {
	n := c.dataMaxOpenConns + c.auxMaxOpenConns +
		c.backupLockMaxOpenConns + c.tempKVMaxOpenConns + c.adminElevationMaxOpenConns +
		startupExtraConns
	if c.enableBridge {
		n += c.bridgeMaxOpenConns + bridgeListenConns
	}
	return n
}

// MaxConnections returns the most PostgreSQL connections one instance built
// with these options can open at the same time (see maxConnections for the
// formula). The application's own pools come on top. Multiply by the number
// of replicas, add any one-off job (migrate) and compare with the server's
// max_connections minus its superuser_reserved_connections.
func MaxConnections(opts ...Option) int {
	cfg := defaultPgConfig()
	for _, opt := range opts {
		opt(&cfg)
	}
	cfg.resolvePools()
	return cfg.maxConnections()
}

// WithDataDBName sets the PostgreSQL database name for the main data store.
func WithDataDBName(name string) Option {
	return func(c *pgConfig) { c.dataDBName = name }
}

// WithAuxDBName sets the PostgreSQL database name for the auxiliary store.
func WithAuxDBName(name string) Option {
	return func(c *pgConfig) { c.auxDBName = name }
}

// WithLogTenant sets the tenant written to and selected from the auxiliary
// log table. An explicit empty value overrides PGPB_LOG_TENANT and leaves
// reads and retention unscoped.
func WithLogTenant(tenant string) Option {
	return func(c *pgConfig) { c.logTenant = tenant }
}

// WithPocketBaseConfig allows passing a custom PocketBase config.
func WithPocketBaseConfig(cfg pocketbase.Config) Option {
	return func(c *pgConfig) { c.pbConfig = cfg }
}

// WithBridge enables the multi-instance realtime bridge.
// When enabled, LISTEN/NOTIFY is used to synchronize SSE subscriptions,
// collection schema changes, and settings across PocketBase instances.
func WithBridge() Option {
	return func(c *pgConfig) { c.enableBridge = true }
}

// NewWithPostgres creates a PocketBase instance backed by PostgreSQL.
//
// The connectionString should be a postgres:// URL pointing to the PostgreSQL server.
// Two databases will be created (or reused): one for data, one for auxiliary.
//
// The function bootstraps PostgreSQL-specific functions (uuid_generate_v7, etc.)
// and registers hooks to neutralize SQLite-specific maintenance crons.
func NewWithPostgres(connectionString string, opts ...Option) *pocketbase.PocketBase {
	cfg := defaultPgConfig()
	for _, opt := range opts {
		opt(&cfg)
	}
	cfg.resolvePools()

	// Set the session parameter once, before deriving any pool or LISTEN URL.
	scopedURL, schemaErr := cfg.schemaURL(connectionString)
	if schemaErr == nil {
		connectionString = scopedURL
	}
	pbCfg := cfg.pbConfig
	pbCfg.DBConnect = routeDBConnect(connectionString, cfg)
	pbCfg.DataMaxOpenConns = cfg.dataMaxOpenConns
	pbCfg.DataMaxIdleConns = cfg.dataMaxIdleConns
	pbCfg.AuxMaxOpenConns = cfg.auxMaxOpenConns
	pbCfg.AuxMaxIdleConns = cfg.auxMaxIdleConns

	app := pocketbase.NewWithConfig(pbCfg)
	app.Store().Set("pgpb_log_tenant", cfg.logTenant)
	if cfg.schema != "" {
		app.Store().Set("pgpb_schema_lock_salt", hashJobID(cfg.schema))
	}

	app.OnBootstrap().Bind(&hook.Handler[*core.BootstrapEvent]{
		Id: "pgpb_log_connection_budget",
		Func: func(e *core.BootstrapEvent) error {
			slog.Info("pgpb: connection budget of this instance",
				slog.Int("max", cfg.maxConnections()),
				slog.Int("data", cfg.dataMaxOpenConns),
				slog.Int("aux", cfg.auxMaxOpenConns),
				slog.Int("backupLock", cfg.backupLockMaxOpenConns),
				slog.Int("tempKV", cfg.tempKVMaxOpenConns),
				slog.Int("adminElevation", cfg.adminElevationMaxOpenConns),
				slog.Bool("bridge", cfg.enableBridge),
				slog.Int("bridgePool", cfg.bridgeMaxOpenConns),
				slog.Int("bridgeListen", bridgeListenConns),
			)
			return e.Next()
		},
		Priority: -1000,
	})

	// Bootstrap PG functions before migrations run
	app.OnBootstrap().Bind(&hook.Handler[*core.BootstrapEvent]{
		Id: "pgpb_bootstrap_functions",
		Func: func(e *core.BootstrapEvent) error {
			if schemaErr != nil {
				return schemaErr
			}
			for _, dbName := range []string{cfg.dataDBName, cfg.auxDBName} {
				if err := bootstrapFunctions(connectionString, dbName, cfg.schema); err != nil {
					return fmt.Errorf("pgpb: failed to bootstrap functions on %q: %w", dbName, err)
				}
			}
			return e.Next()
		},
		Priority: -999, // run before everything else
	})

	// Backup advisory lock (prevents concurrent backups across replicas)
	bindBackupLock(app, connectionString, cfg)

	// PG-backed temp KV store (for cross-replica state like Apple OAuth name handoff)
	bindTempKV(app, connectionString, cfg)

	// Admin auto-elevation (reads PGPB_ADMIN_EMAILS env var)
	bindAdminElevation(app, connectionString, cfg)

	if cfg.enableBridge {
		bindBridge(app, connectionString, cfg)
	}

	return app
}

// bindBackupLock opens a small connection pool for advisory lock operations
// and registers backup/restore hooks.
func bindBackupLock(app *pocketbase.PocketBase, connString string, cfg pgConfig) {
	u, err := url.Parse(connString)
	if err != nil {
		return
	}
	u.Path = "/" + cfg.dataDBName

	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Id: "pgpb_backup_lock_init",
		Func: func(e *core.ServeEvent) error {
			lockDB, err := sql.Open("pgx", u.String())
			if err != nil {
				slog.Warn("pgpb: failed to open backup lock db (non-fatal)",
					slog.String("error", err.Error()),
				)
				return e.Next()
			}
			lockDB.SetMaxOpenConns(cfg.backupLockMaxOpenConns)
			lockDB.SetMaxIdleConns(1)
			setSidePool(app, "backupLock", lockDB)

			BindBackupLock(app, lockDB)

			// Clean up on terminate
			app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{
				Id: "pgpb_backup_lock_close",
				Func: func(e *core.TerminateEvent) error {
					lockDB.Close()
					return e.Next()
				},
			})

			return e.Next()
		},
		Priority: 996, // before bridge (998)
	})
}

// bindTempKV initializes the PG-backed temp KV store for cross-replica state.
func bindTempKV(app *pocketbase.PocketBase, connString string, cfg pgConfig) {
	u, err := url.Parse(connString)
	if err != nil {
		return
	}
	u.Path = "/" + cfg.dataDBName

	kvDB, err := sql.Open("pgx", u.String())
	if err != nil {
		slog.Warn("pgpb: failed to open temp KV db (non-fatal)",
			slog.String("error", err.Error()),
		)
		return
	}
	kvDB.SetMaxOpenConns(cfg.tempKVMaxOpenConns)
	kvDB.SetMaxIdleConns(1)
	setSidePool(app, "tempKV", kvDB)

	BindTempKV(app, kvDB)

	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{
		Id: "pgpb_tempkv_close",
		Func: func(e *core.TerminateEvent) error {
			kvDB.Close()
			return e.Next()
		},
	})
}

// bindAdminElevation sets up the admin auto-elevation middleware.
func bindAdminElevation(app *pocketbase.PocketBase, connString string, cfg pgConfig) {
	u, err := url.Parse(connString)
	if err != nil {
		return
	}
	u.Path = "/" + cfg.dataDBName

	elevDB, err := sql.Open("pgx", u.String())
	if err != nil {
		slog.Warn("pgpb: failed to open admin elevation db (non-fatal)",
			slog.String("error", err.Error()),
		)
		return
	}
	elevDB.SetMaxOpenConns(cfg.adminElevationMaxOpenConns)
	elevDB.SetMaxIdleConns(1)
	setSidePool(app, "adminElevation", elevDB)

	BindAdminElevation(app, elevDB)

	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{
		Id: "pgpb_admin_elevation_close",
		Func: func(e *core.TerminateEvent) error {
			elevDB.Close()
			return e.Next()
		},
	})
}

// bindBridge wires the multi-instance realtime bridge into PocketBase's lifecycle.
func bindBridge(app *pocketbase.PocketBase, connString string, cfg pgConfig) {
	// Build connection URL for the data database (used by LISTEN connections)
	u, err := url.Parse(connString)
	if err != nil {
		panic("pgpb: invalid connection string for bridge: " + err.Error())
	}
	u.Path = "/" + cfg.dataDBName
	dataConnURL := u.String()

	// Open a dedicated sql.DB for bridge operations (separate from PB's pool)
	bridgeDB, err := sql.Open("pgx", dataConnURL)
	if err != nil {
		panic("pgpb: failed to open bridge database: " + err.Error())
	}
	bridgeDB.SetMaxOpenConns(cfg.bridgeMaxOpenConns)
	bridgeDB.SetMaxIdleConns(min(2, cfg.bridgeMaxOpenConns))
	setSidePool(app, "bridge", bridgeDB)

	ctx, cancel := context.WithCancel(context.Background())

	// loops tracks the bridge goroutines; terminate waits for them, so no
	// reload or handler runs against an app that is being torn down.
	var loops sync.WaitGroup

	bridge := &RealtimeBridge{
		channelID:      genChannelID() + schemaSuffix(cfg.schema),
		channelSuffix:  schemaSuffix(cfg.schema),
		db:             bridgeDB,
		connURL:        dataConnURL,
		reconnectDelay: cfg.listenReconnectDelay,
		pingInterval:   cfg.listenPingInterval,
	}

	// A lost LISTEN connection loses the notifications sent while it was
	// down. Once it listens again, reload everything those notifications
	// would have refreshed before trusting the caches again.
	bridge.onRelisten = func(channel string) {
		if ctx.Err() != nil {
			return
		}
		switch channel {
		case bridge.sharedChannel(), bridge.cacheChannel():
		default:
			return // direct channel: lost messages cannot be recovered
		}
		if err := app.ReloadCachedCollections(); err != nil {
			slog.Warn("pgpb bridge: collection reload after reconnect failed",
				slog.String("error", err.Error()),
			)
		}
		if err := app.ReloadSettings(); err != nil {
			slog.Warn("pgpb bridge: settings reload after reconnect failed",
				slog.String("error", err.Error()),
			)
		}
		if channel == bridge.sharedChannel() && bridge.broker != nil {
			if err := bridge.resyncRemoteClients(ctx, bridge.broker); err != nil {
				slog.Warn("pgpb bridge: remote client resync after reconnect failed",
					slog.String("error", err.Error()),
				)
			}
		}
	}

	// On serve: create tables, start background loops
	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{
		Id: "pgpb_bridge_start",
		Func: func(e *core.ServeEvent) error {
			if err := bridge.createTables(); err != nil {
				return err
			}

			// Install triggers on _collections and _params (settings) for database-level
			// cache invalidation (catches migrations, direct SQL, all write paths).
			if err := bridge.createCacheInvalidationTriggers(); err != nil {
				return err
			}

			bridge.broker = app.SubscriptionsBroker()

			// Start heartbeat
			loops.Go(func() { bridge.heartbeatLoop(ctx) })

			// Listen on shared channel for collection/settings/subscription broadcasts
			sharedReady := make(chan struct{})
			loops.Go(func() {
				bridge.listenSharedChannel(ctx, func() {
					close(sharedReady)
				}, func(msg bridgeMessage) {
					handleSharedMessage(app, bridge, msg)
				})
			})

			// Listen on direct channel for client-targeted messages
			directReady := make(chan struct{})
			loops.Go(func() {
				bridge.listenDirectChannel(ctx, func() {
					close(directReady)
				}, func(dm directMessage) {
					handleDirectMessage(app, bridge, dm)
				})
			})

			// Listen for trigger-based cache invalidation (database-level safety net)
			cacheReady := make(chan struct{})
			loops.Go(func() {
				bridge.listenCacheInvalidation(ctx, func() {
					close(cacheReady)
				}, func(tableName string) {
					switch tableName {
					case "_collections":
						if err := app.ReloadCachedCollections(); err != nil {
							slog.Warn("pgpb bridge: trigger-based collection reload failed",
								slog.String("error", err.Error()),
							)
						}
					case "_params":
						if err := app.ReloadSettings(); err != nil {
							slog.Warn("pgpb bridge: trigger-based settings reload failed",
								slog.String("error", err.Error()),
							)
						}
					}
				})
			})

			// Wait for listeners to be ready before proceeding
			<-sharedReady
			<-directReady
			<-cacheReady

			slog.Info("pgpb bridge: started",
				slog.String("channelID", bridge.channelID),
			)

			return e.Next()
		},
		Priority: 998, // just before cron start (999)
	})

	// On terminate: cancel background goroutines, close bridge DB
	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{
		Id: "pgpb_bridge_stop",
		Func: func(e *core.TerminateEvent) error {
			cancel()
			loops.Wait()
			bridgeDB.Close()
			return e.Next()
		},
	})

	// On realtime connect: wrap client with BridgedClient
	app.OnRealtimeConnectRequest().Bind(&hook.Handler[*core.RealtimeConnectRequestEvent]{
		Id: "pgpb_bridge_connect",
		Func: func(e *core.RealtimeConnectRequestEvent) error {
			bc := NewBridgedClient(e.Client, bridge)
			e.Client = bc
			return e.Next()
		},
		Priority: -999, // run first
	})

	// On subscription change: broadcast via bridge
	app.OnRealtimeSubscribeRequest().Bind(&hook.Handler[*core.RealtimeSubscribeRequestEvent]{
		Id: "pgpb_bridge_subscribe",
		Func: func(e *core.RealtimeSubscribeRequestEvent) error {
			err := e.Next()
			if err != nil {
				return err
			}

			// After subscriptions are applied, broadcast changes
			if bc, ok := e.Client.(*BridgedClient); ok {
				if bcErr := bc.BroadcastChanges(e.Request.Context()); bcErr != nil {
					slog.Warn("pgpb bridge: failed to broadcast subscription changes",
						slog.String("clientId", bc.Client.Id()),
						slog.String("error", bcErr.Error()),
					)
				}
			}

			return nil
		},
		Priority: 999, // run last
	})

	// On collection changes: broadcast via bridge
	collectionChangeHandler := &hook.Handler[*core.CollectionRequestEvent]{
		Id: "pgpb_bridge_collection_change",
		Func: func(e *core.CollectionRequestEvent) error {
			err := e.Next()
			if err != nil {
				return err
			}
			if bcErr := bridge.broadcastCollectionChanged(e.Request.Context()); bcErr != nil {
				slog.Warn("pgpb bridge: failed to broadcast collection change",
					slog.String("error", bcErr.Error()),
				)
			}
			return nil
		},
		Priority: 999,
	}
	app.OnCollectionCreateRequest().Bind(collectionChangeHandler)
	app.OnCollectionUpdateRequest().Bind(collectionChangeHandler)
	app.OnCollectionDeleteRequest().Bind(collectionChangeHandler)

	// On collection import: broadcast via bridge
	app.OnCollectionsImportRequest().Bind(&hook.Handler[*core.CollectionsImportRequestEvent]{
		Id: "pgpb_bridge_collection_import",
		Func: func(e *core.CollectionsImportRequestEvent) error {
			err := e.Next()
			if err != nil {
				return err
			}
			if bcErr := bridge.broadcastCollectionChanged(e.Request.Context()); bcErr != nil {
				slog.Warn("pgpb bridge: failed to broadcast collection import",
					slog.String("error", bcErr.Error()),
				)
			}
			return nil
		},
		Priority: 999,
	})

	// On settings change: broadcast via bridge
	app.OnSettingsUpdateRequest().Bind(&hook.Handler[*core.SettingsUpdateRequestEvent]{
		Id: "pgpb_bridge_settings_change",
		Func: func(e *core.SettingsUpdateRequestEvent) error {
			err := e.Next()
			if err != nil {
				return err
			}
			if bcErr := bridge.broadcastSettingsUpdated(e.Request.Context()); bcErr != nil {
				slog.Warn("pgpb bridge: failed to broadcast settings change",
					slog.String("error", bcErr.Error()),
				)
			}
			return nil
		},
		Priority: 999,
	})
}

// handleSharedMessage processes messages received on the shared bridge channel.
func handleSharedMessage(app *pocketbase.PocketBase, bridge *RealtimeBridge, msg bridgeMessage) {
	switch msg.Type {
	case msgTypeCollectionUpdated:
		if err := app.ReloadCachedCollections(); err != nil {
			slog.Warn("pgpb bridge: failed to reload collections",
				slog.String("error", err.Error()),
			)
		}

	case msgTypeSettingsUpdated:
		if err := app.ReloadSettings(); err != nil {
			slog.Warn("pgpb bridge: failed to reload settings",
				slog.String("error", err.Error()),
			)
		}

	case msgTypeSubscriptionUpsert:
		var rec clientRecord
		if err := json.Unmarshal(msg.Data, &rec); err != nil {
			slog.Warn("pgpb bridge: failed to parse subscription upsert",
				slog.String("error", err.Error()),
			)
			return
		}

		// Skip if sent by this instance
		if rec.UpdatedByChannel == bridge.channelID {
			return
		}

		// Check if client already exists in broker
		existing, err := app.SubscriptionsBroker().ClientById(rec.ClientID)
		if err == nil {
			// Update existing remote client
			if bc, ok := existing.(*BridgedClient); ok && bc.IsRemote() {
				bc.ReceiveChanges(rec)
			}
			return
		}

		// Register new remote client
		bc := NewRemoteBridgedClient(rec, bridge)
		app.SubscriptionsBroker().Register(bc)

	case msgTypeSubscriptionDelete:
		var data struct {
			ClientID string `json:"client_id"`
		}
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			return
		}
		app.SubscriptionsBroker().Unregister(data.ClientID)

	case msgTypeChannelOffline:
		var data struct {
			ChannelID string `json:"channel_id"`
		}
		if err := json.Unmarshal(msg.Data, &data); err != nil {
			return
		}

		// Remove all remote clients from the dead channel
		for id, client := range app.SubscriptionsBroker().Clients() {
			if bc, ok := client.(*BridgedClient); ok && bc.IsRemote() && bc.record.ChannelID == data.ChannelID {
				app.SubscriptionsBroker().Unregister(id)
			}
		}
	}
}

// handleDirectMessage processes messages received on this instance's direct channel.
func handleDirectMessage(app *pocketbase.PocketBase, bridge *RealtimeBridge, dm directMessage) {
	client, err := app.SubscriptionsBroker().ClientById(dm.ClientID)
	if err != nil {
		slog.Debug("pgpb bridge: direct message for unknown client",
			slog.String("clientId", dm.ClientID),
		)
		return
	}

	// Only deliver to local clients (not remote BridgedClients)
	if bc, ok := client.(*BridgedClient); ok && bc.IsRemote() {
		slog.Warn("pgpb bridge: direct message arrived for remote client",
			slog.String("clientId", dm.ClientID),
		)
		return
	}

	client.Send(dm.Message)
}

// routeDBConnect returns a DBConnectFunc that routes PB's data.db/auxiliary.db
// paths to the correct PostgreSQL databases.
func routeDBConnect(connectionString string, cfg pgConfig) core.DBConnectFunc {
	dataConnect := PostgresDBConnect(connectionString,
		WithMaxOpenConns(cfg.dataMaxOpenConns),
		WithMaxIdleConns(cfg.dataMaxIdleConns),
	)
	auxConnect := PostgresDBConnect(connectionString,
		WithMaxOpenConns(cfg.auxMaxOpenConns),
		WithMaxIdleConns(cfg.auxMaxIdleConns),
	)

	return func(dbPath string) (*dbx.DB, error) {
		// PB calls with paths like "/path/to/pb_data/data.db" and "/path/to/pb_data/auxiliary.db"
		if strings.Contains(dbPath, "auxiliary") {
			return auxConnect(cfg.auxDBName)
		}
		return dataConnect(cfg.dataDBName)
	}
}

// sidePoolsStoreKey is the app.Store() key of the overlay's side pools
// (name -> *sql.DB), kept so their limits can be inspected.
const sidePoolsStoreKey = "pgpb_side_pools"

func setSidePool(app *pocketbase.PocketBase, name string, db *sql.DB) {
	pools, _ := app.Store().GetOrSet(sidePoolsStoreKey, func() any {
		return &sync.Map{}
	}).(*sync.Map)
	pools.Store(name, db)
}

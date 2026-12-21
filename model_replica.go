package core

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"

	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"
)

// modelPools belongs to a logical database, including every replica pool.
// Keeping ownership on the GORM configuration also covers legacy NewModel users.
type modelPools struct {
	pools []*sql.DB
	once  sync.Once
	err   error
}

func (*modelPools) Name() string              { return "core:model_pools" }
func (*modelPools) Initialize(*gorm.DB) error { return nil }
func (p *modelPools) close() error {
	p.once.Do(func() {
		for _, pool := range p.pools {
			p.err = errors.Join(p.err, pool.Close())
		}
	})
	return p.err
}

// CloseDB closes the primary and all replica pools owned by a Core database.
// Callers of NewModel may use it for cleanup; application-owned pools are closed
// automatically during shutdown. Sessions share the same pools.
func CloseDB(db *DB) error {
	if db == nil {
		return nil
	}
	if owner, ok := db.Config.Plugins["core:model_pools"].(*modelPools); ok {
		return owner.close()
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	return pool.Close()
}

func openDB(conf Options, debug, colorful bool, name ...string) (db *DB, err error) {
	policy, configured := conf["read_policy"]
	if configured && policy != "primary" && policy != "replica" {
		return nil, errors.New("database read_policy must be primary or replica")
	}
	replicas, err := modelReplicaConfigs(conf, name...)
	if err != nil {
		return nil, err
	}
	db, err = openSingleDB(conf, debug, colorful, name...)
	if err != nil {
		return nil, err
	}
	owner := &modelPools{}
	defer func() {
		if err != nil {
			_ = owner.close()
		}
	}()
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	owner.pools = append(owner.pools, pool)
	if err = db.Use(owner); err != nil {
		return nil, err
	}
	var explicit PrimaryReads
	var dialectors []gorm.Dialector
	for _, replica := range replicas {
		// DSN resolution is already complete; do not apply the primary's env override.
		node, e := openDatabaseDSN(replica, replica.GetString("dsn"), debug, colorful)
		if e != nil {
			return nil, errors.New("database replica initialization failed")
		}
		nodePool, e := node.DB()
		if e != nil {
			_ = CloseDB(node)
			return nil, e
		}
		owner.pools = append(owner.pools, nodePool)
		if policy == "primary" {
			explicit = append(explicit, node)
			continue
		}
		switch dial := node.Dialector.(type) {
		case *mysql.Dialector:
			cfg := *dial.Config
			cfg.Conn, cfg.SkipInitializeWithVersion = nodePool, true
			dialectors = append(dialectors, mysql.New(cfg))
		case *postgres.Dialector:
			cfg := *dial.Config
			cfg.Conn = nodePool
			dialectors = append(dialectors, postgres.New(cfg))
		}
	}
	if len(explicit) > 0 {
		err = db.Use(explicit)
	} else if len(dialectors) > 0 {
		err = registerModelReplicas(db, dialectors)
	}
	if err != nil {
		return nil, errors.New("database replica resolver initialization failed")
	}
	return db, nil
}

// PrimaryReads 为已有主库挂接显式读取的从库。手动挂接时由调用方管理各池生命周期。
type PrimaryReads []*DB

func (PrimaryReads) Name() string { return "core:primary_reads" }

func (nodes PrimaryReads) Initialize(db *DB) error {
	// 写操作在 GORM 开启默认事务前恢复主库，已有事务保持原连接。
	write := func(tx *DB) {
		for _, node := range nodes {
			if tx.Statement.ConnPool == node.Statement.ConnPool {
				tx.Statement.ConnPool = tx.Config.ConnPool
				return
			}
		}
	}
	for _, err := range []error{
		db.Callback().Create().Before("*").Register("core:primary_write", write),
		db.Callback().Update().Before("*").Register("core:primary_write", write),
		db.Callback().Delete().Before("*").Register("core:primary_write", write),
		db.Callback().Raw().Before("*").Register("core:primary_write", write),
	} {
		if err != nil {
			return err
		}
	}
	return nil
}

// ReplicaDBs 返回 primary 策略的从库，供应用启动时按物理池安装资源限制。
func ReplicaDBs(db *DB) PrimaryReads {
	nodes, _ := db.Config.Plugins[PrimaryReads(nil).Name()].(PrimaryReads)
	return nodes
}

type replicaRead struct{}

// ReadReplica 用于 db.Clauses(core.ReadReplica)，只在允许延迟的读取或只读事务之前指定。
var ReadReplica replicaRead

func (replicaRead) Build(clause.Builder) {}
func (replicaRead) ModifyStatement(stmt *gorm.Statement) {
	if nodes := ReplicaDBs(stmt.DB); len(nodes) > 0 {
		if stmt.ConnPool == stmt.DB.Config.ConnPool {
			stmt.ConnPool = nodes[rand.IntN(len(nodes))].Statement.ConnPool
		}
		return
	}
	dbresolver.Read.ModifyStatement(stmt)
}

func registerModelReplicas(db *DB, replicas []gorm.Dialector) error {
	return db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicas, Policy: dbresolver.RandomPolicy{}}))
}

func modelReplicaConfigs(conf Options, name ...string) ([]Options, error) {
	raw, exists := conf["replicas"]
	if !exists {
		return nil, nil
	}
	var entries []Options
	switch list := raw.(type) {
	case []Options:
		entries = list
	case []any:
		for _, entry := range list {
			switch v := entry.(type) {
			case Options:
				entries = append(entries, v)
			case map[string]any:
				entries = append(entries, Options(v))
			default:
				return nil, errors.New("database replicas must contain mappings")
			}
		}
	default:
		return nil, errors.New("database replicas must be a list")
	}
	if len(entries) > 0 {
		switch conf.GetString("type") {
		case "mysql", "mariadb", "pg", "postgres", "pgsql":
		default:
			return nil, errors.New("database replicas require MySQL, MariaDB or PostgreSQL")
		}
	}
	databaseName := "default"
	if len(name) > 0 && name[0] != "" {
		databaseName = name[0]
	}
	seen := make(map[string]bool)
	result := make([]Options, 0, len(entries))
	for i, original := range entries {
		entry := make(Options, len(original))
		for k, v := range original {
			entry[k] = v
		}
		entry.ExpandEnv()
		nodeName := entry.GetString("name")
		if nodeName == "" || strings.TrimSpace(nodeName) != nodeName {
			return nil, fmt.Errorf("database replica %d requires a name", i+1)
		}
		for _, ch := range nodeName {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-') {
				return nil, fmt.Errorf("database replica %d has an invalid name", i+1)
			}
		}
		key := normalizeDatabaseEnvName(nodeName)
		if seen[key] {
			return nil, errors.New("database replica names must be unique after environment normalization")
		}
		seen[key] = true
		merged := make(Options)
		for k, v := range conf {
			if k != "replicas" && k != "dsn" {
				merged[k] = v
			}
		}
		for k, v := range entry {
			switch k {
			case "name", "dsn", "max_open_conns", "max_idle_conns", "conn_max_lifetime":
				merged[k] = v
			default:
				return nil, fmt.Errorf("database replica %d contains an unsupported option", i+1)
			}
		}
		merged["dsn"] = databaseDSN(entry, databaseName+"_"+nodeName)
		if merged.GetString("dsn") == "" {
			return nil, fmt.Errorf("database replica %d requires a DSN", i+1)
		}
		result = append(result, merged)
	}
	return result, nil
}

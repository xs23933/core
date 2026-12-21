package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/plugin/dbresolver"
)

func TestModelReplicaConfig(t *testing.T) {
	t.Setenv("CORE_DATABASE_DSN", "primary-env")
	t.Setenv("CORE_DATABASE_DEFAULT_R1_DSN", "replica-env")
	t.Setenv("REPLICA_DSN", "expanded-replica")
	cfg := Options{"type": "mariadb", "dsn": "primary", "max_open_conns": 17, "replicas": []any{
		map[string]any{"name": "r1", "dsn": "ignored"},
		Options{"name": "r2", "dsn": "${ENV:REPLICA_DSN}", "max_open_conns": 3},
	}}
	replicas, err := modelReplicaConfigs(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if replicas[0].GetString("dsn") != "replica-env" || replicas[1].GetString("dsn") != "expanded-replica" {
		t.Fatalf("DSNs: %#v", replicas)
	}
	if replicas[0].GetInt("max_open_conns") != 17 || replicas[1].GetInt("max_open_conns") != 3 {
		t.Fatal("pool inheritance/override")
	}
	if replicas[1].GetString("type") != "mariadb" {
		t.Fatal("dialect inheritance")
	}
	named, err := modelReplicaConfigs(cfg, "analytics")
	if err != nil || named[0].GetString("dsn") != "ignored" {
		t.Fatalf("named DB isolation: %v, %v", named, err)
	}
	originalReplica := cfg["replicas"].([]any)[1].(Options)
	if originalReplica.GetString("dsn") != "${ENV:REPLICA_DSN}" {
		t.Fatal("mutated input")
	}
	for _, tp := range []string{"mysql", "mariadb", "pg", "postgres", "pgsql"} {
		if _, err := modelReplicaConfigs(Options{"type": tp, "replicas": []Options{{"name": "r", "dsn": "replica"}}}); err != nil {
			t.Fatalf("%s: %v", tp, err)
		}
	}
}

func TestModelReplicaConfigRejectsInvalidBeforeOpening(t *testing.T) {
	cases := []Options{
		{"replicas": "bad"},
		{"replicas": nil},
		{"replicas": []any{"secret-dsn"}},
		{"replicas": []Options{{"dsn": "secret-dsn"}}},
		{"replicas": []Options{{"name": "r"}}},
		{"replicas": []Options{{"name": "bad name", "dsn": "secret-dsn"}}},
		{"replicas": []Options{{"name": "r-a", "dsn": "x"}, {"name": "R_A", "dsn": "y"}}},
		{"replicas": []Options{{"name": "r", "dsn": "x", "type": "pg"}}},
		{"type": "sqlite", "replicas": []Options{{"name": "r", "dsn": "secret-dsn"}}},
	}
	for i, cfg := range cases {
		if _, ok := cfg["type"]; !ok {
			cfg["type"] = "mysql"
		}
		db, err := openDB(cfg, false, false)
		if err == nil || db != nil {
			t.Fatalf("case %d accepted", i)
		}
	}
}

// Separate SQLite files make routing observable without a replication server.
// Production configuration restricts replicas to MySQL/MariaDB/PostgreSQL.
func TestModelReplicaRoutingAndShutdown(t *testing.T) {
	for _, policy := range []string{"replica", "primary"} {
		t.Run(policy, func(t *testing.T) { testReplicaRouting(t, policy) })
	}
}
func testReplicaRouting(t *testing.T, policy string) {
	primary, err := openDB(Options{"type": "sqlite", "dsn": filepath.Join(t.TempDir(), "primary.db")}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := primary.Config.Plugins["core:model_pools"].(*modelPools)
	t.Cleanup(func() { _ = CloseDB(primary) })
	setup := func(db *DB, marker int) {
		t.Helper()
		if err := db.Exec("CREATE TABLE probes (id integer primary key, marker integer)").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("INSERT INTO probes (id,marker) VALUES (1,?)", marker).Error; err != nil {
			t.Fatal(err)
		}
	}
	setup(primary, 100)
	var replicas []gorm.Dialector
	var nodes PrimaryReads
	for i := 1; i <= 2; i++ {
		node, err := openDB(Options{"type": "sqlite", "dsn": filepath.Join(t.TempDir(), fmt.Sprintf("r%d.db", i))}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		setup(node, i)
		nodes = append(nodes, node)
		pool, _ := node.DB()
		owner.pools = append(owner.pools, pool)
		replicas = append(replicas, sqlite.Dialector{Conn: pool})
	}
	if policy == "primary" {
		err = primary.Use(nodes)
	} else {
		err = registerModelReplicas(primary, replicas)
	}
	if err != nil {
		t.Fatal(err)
	}
	type probe struct {
		ID     int
		Marker int
	}
	seen := map[int]bool{}
	if policy == "primary" {
		var plain probe
		if err := primary.Table("probes").Take(&plain).Error; err != nil || plain.Marker != 100 {
			t.Fatalf("默认读主库 %v %v", plain, err)
		}
		if err := primary.Clauses(ReadReplica).Transaction(func(tx *DB) error {
			var first, second probe
			if err := tx.Table("probes").Take(&first).Error; err != nil {
				return err
			}
			if err := tx.Clauses(ReadReplica).Raw("SELECT * FROM probes").Scan(&second).Error; err != nil {
				return err
			}
			if first.Marker == 100 || first != second {
				return fmt.Errorf("只读事务漂移 %v %v", first, second)
			}
			return nil
		}, &sql.TxOptions{ReadOnly: true}); err != nil {
			t.Fatal(err)
		}
		if err := primary.Clauses(ReadReplica).Table("probes").Where("id = ?", 1).Update("marker", 100).Error; err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < 100; i++ {
		var row probe
		read := primary.WithContext(context.Background())
		if policy == "primary" {
			read = read.Clauses(ReadReplica)
		}
		if err := read.Table("probes").First(&row, 1).Error; err != nil {
			t.Fatal(err)
		}
		if row.Marker != 1 && row.Marker != 2 {
			t.Fatalf("read from primary: %+v", row)
		}
		seen[row.Marker] = true
	}
	if len(seen) != 2 {
		t.Fatalf("both replicas not selected: %v", seen)
	}
	var row probe
	if err := primary.Clauses(dbresolver.Write).Table("probes").First(&row, 1).Error; err != nil || row.Marker != 100 {
		t.Fatalf("force primary: %+v, %v", row, err)
	}
	if err := primary.Table("probes").Where("id = ?", 1).Update("marker", 101).Error; err != nil {
		t.Fatal(err)
	}
	if err := primary.Transaction(func(tx *DB) error {
		var row probe
		if err := tx.Clauses(ReadReplica).Table("probes").First(&row, 1).Error; err != nil {
			return err
		}
		if row.Marker != 101 {
			return fmt.Errorf("transaction read replica: %+v", row)
		}
		return tx.Table("probes").Where("id = ?", 1).Update("marker", 102).Error
	}); err != nil {
		t.Fatal(err)
	}
	locked := primary.Session(&gorm.Session{DryRun: true}).Clauses(clause.Locking{Strength: "UPDATE"}).Table("probes").Find(&[]probe{})
	if locked.Statement.ConnPool != owner.pools[0] {
		t.Fatal("locking read did not select primary")
	}
	r := &applicationResources{dbs: map[string]*DB{"default": primary}}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	for i, pool := range owner.pools {
		if err := pool.Ping(); !errors.Is(err, sql.ErrConnDone) && (err == nil || err.Error() != "sql: database is closed") {
			t.Fatalf("pool %d not closed: %v", i, err)
		}
	}
}

// Opt-in integration exercises production dialectors, initialization and cleanup.
// Only SELECT is issued; the databases need no application tables or replication.
func TestModelReplicaDatabaseIntegration(t *testing.T) {
	for _, tp := range []string{"mysql", "mariadb", "pg"} {
		for _, policy := range []string{"replica", "primary"} {
			t.Run(tp+"/"+policy, func(t *testing.T) {
				primaryDSN := os.Getenv("CORE_TEST_" + normalizeDatabaseEnvName(tp) + "_PRIMARY_DSN")
				replicaDSN := os.Getenv("CORE_TEST_" + normalizeDatabaseEnvName(tp) + "_REPLICA_DSN")
				if primaryDSN == "" || replicaDSN == "" {
					t.Skip("integration DSNs not configured")
				}
				db, err := openDB(Options{
					"type": tp, "read_policy": policy, "dsn": primaryDSN, "max_open_conns": 11,
					"replicas": []Options{
						{"name": "r1", "dsn": replicaDSN, "max_open_conns": 3},
						{"name": "r2", "dsn": replicaDSN, "max_open_conns": 4},
					},
				}, false, false, "integration")
				if err != nil {
					t.Fatal(err)
				}
				defer CloseDB(db)
				owner := db.Config.Plugins["core:model_pools"].(*modelPools)
				if len(owner.pools) != 3 {
					t.Fatalf("pool count: %d", len(owner.pools))
				}
				for i, want := range []int{11, 3, 4} {
					if got := owner.pools[i].Stats().MaxOpenConnections; got != want {
						t.Fatalf("pool %d max connections: %d, want %d", i, got, want)
					}
				}
				if policy == "primary" {
					if len(ReplicaDBs(db)) != 2 {
						t.Fatal("从库数量不符")
					}
					selected, err := db.Clauses(ReadReplica).DB()
					if err != nil || selected == owner.pools[0] {
						t.Fatal("显式读取未选择从库")
					}
				}
				for _, mode := range []clause.Expression{ReadReplica, dbresolver.Write} {
					var one int
					if err := db.Clauses(mode).Raw("SELECT 1").Scan(&one).Error; err != nil || one != 1 {
						t.Fatalf("%v: %d %v", mode, one, err)
					}
				}
				if err := CloseDB(db); err != nil {
					t.Fatal(err)
				}
				for i, pool := range owner.pools {
					if err := pool.Ping(); err == nil {
						t.Fatalf("pool %d still open", i)
					}
				}
			})
		}
	}

}
func TestModelReplicaYAMLAndSingleDatabaseCompatibility(t *testing.T) {
	t.Setenv("CORE_REPLICA_YAML_DSN", "replica-from-env")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`database:
  default:
    type: pg
    dsn: primary
    replicas:
      - name: r1
        dsn: "${ENV:CORE_REPLICA_YAML_DSN}"
`), 0600); err != nil {
		t.Fatal(err)
	}
	conf := LoadConfigFile(path)
	databases := conf.GetMap("database")
	cfg := databases.GetMap("default")
	replicas, err := modelReplicaConfigs(cfg)
	if err != nil || len(replicas) != 1 || replicas[0].GetString("dsn") != "replica-from-env" {
		t.Fatalf("YAML configuration: %v, %v", replicas, err)
	}
	for _, replicas := range []any{[]any{}, []Options{}} {
		db, err := openDB(Options{"type": "sqlite", "dsn": filepath.Join(t.TempDir(), "single.db"), "replicas": replicas}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := db.Config.Plugins["gorm:db_resolver"]; exists {
			t.Fatal("empty replicas enabled routing")
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := CloseDB(db); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
}

func TestReadPolicyValidation(t *testing.T) {
	for _, policy := range []any{nil, 1, "", "unrecognized"} {
		db, err := openDB(Options{"type": "sqlite", "dsn": ":memory:", "read_policy": policy}, false, false)
		if err == nil {
			CloseDB(db)
			t.Fatalf("错误策略被接受 %v", policy)
		}
	}
}

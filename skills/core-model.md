---
name: core-model
description: Core Framework 数据模型定义、自定义类型、分页查询、事务和数据库连接管理
tags: [go, core-framework, model, gorm, database, uuid, money]
---

# Core Model 开发技能


新项目的模型放 internal/models，由 internal/app 注入数据库；目录与 domain 边界见
[core-architecture.md](core-architecture.md)。带 GORM 支持的 YAML 枚举同目录生成，
参见 [core-gen.md](core-gen.md)；构造器不执行迁移。

## 触发条件

当用户请求以下内容时激活此 Skill：

- "创建数据模型" / "定义表结构" / "添加 Model"
- "使用 UUID / Money / JSON / Date 类型"
- "分页查询" / "FindPage" / "Where 条件"
- "数据库事务" / "WithTransaction"
- "ClickHouse DDL" / "多数据库连接"
- "Enum 枚举类型" → 见 core-utils.md

## 1. 基础模型选择

Core 提供四种基础模型，按主键类型选择：

| 基础模型 | 主键类型 | 适用场景 |
| -------- | -------- | -------- |
| `core.Model` | `uid.UID`（12字节短ID） | 默认选择，URL友好 |
| `core.Models` | `core.UUID`（32字节hex） | 需要全局唯一性、分布式系统 |
| `core.SModels` | `sid.ID`（雪花ID，int64） | 高性能自增、排序需求 |
| `core.IModel` | `core.IntID`（uint自增） | 遗留系统、简单自增 |

```go
// 默认选择
type User struct {
    core.Model  // ID uid.UID + CreatedAt + UpdatedAt + DeletedAt
    Username string `json:"username" gorm:"size:64;uniqueIndex;not null"`
}

// 需要 UUID 主键
type Tenant struct {
    core.Models  // ID core.UUID + CreatedAt + UpdatedAt + DeletedAt
    Name string `json:"name" gorm:"size:128;not null"`
}

// 需要雪花ID
type Order struct {
    core.SModels  // ID sid.ID + CreatedAt + UpdatedAt + DeletedAt
    Amount core.Money `json:"amount"`
}
```

### BeforeCreate 自动填充

所有基础模型的 `BeforeCreate` 已内置主键自动生成，无需手动处理：

```go
// core.Model — 自动生成 uid.UID
func (m *Model) BeforeCreate(tx *DB) error {
    if m.ID.IsEmpty() { m.ID = uid.New() }
    return nil
}

// core.Models — 自动生成 UUID
func (m *Models) BeforeCreate(tx *DB) error {
    if m.ID.IsEmpty() { m.ID = NewUUID() }
    return nil
}

// core.SModels — 自动生成雪花ID
func (m *SModels) BeforeCreate(tx *DB) error {
    if m.ID == 0 { m.ID = SnID.MustGenerate() }
    return nil
}
```

## 2. 自定义数据库类型

### UUID（32字节hex，CHAR(32)）

```go
type Article struct {
    core.Models
    Title string    `json:"title" gorm:"size:255"`
    TagID core.UUID `json:"tag_id" gorm:"size:32;index"`
}

// 创建
id := core.NewUUID()

// 解析
u, err := core.UUIDFromString("a1b2c3d4...")
u := core.MustUUID("a1b2c3d4...")  // 解析失败返回 UuidNil

// 判空
if id.IsEmpty() { ... }

// 集合操作（定义在 utils.go）
ids := core.SafeToUUIDs(anyValue)       // any → []UUID，安全转换
ids := core.ExtractUUIDs(items)          // []T{GetUUID() UUID} → []UUID
strs := core.ToStrings(uuids)            // []UUID → []string
```

### JSON（json 字段）

```go
type Config struct {
    core.Model
    Data core.JSON `json:"data" gorm:"type:json"`
}

// 赋值
config.Data = core.JSON(`{"key":"value"}`)

// MySQL 自动 CAST AS JSON，PostgreSQL 使用 JSONB
```

### Money（浮点金额，DECIMAL）

> ⚠️ `Money` 已标记 Deprecated，新项目建议使用 `coins.Money`（coin 包）。现有代码可继续使用。

```go
type Product struct {
    core.Model
    Price core.Money `json:"price" gorm:"type:decimal(12,2)"`
}

// 运算
total := price.MulInt(3)        // 乘整数
each := total.DivInt(3)         // 除整数
sum := price1.AddInt(100)       // 加整数
diff := price1.SubInt(50)       // 减整数
fixed := price.ToFixed(2)       // 保留2位
rounded := price.ToRound(2)     // 四舍五入
floored := price.ToFloor(2)     // 向下取整
equal := price1.IsEqual(price2) // 精度比较

// 解析
m := core.ParseMoney(anyValue)
```

### IntMoney（整数金额，存储分，BIGINT）

```go
type Wallet struct {
    core.Model
    Balance core.IntMoney `json:"balance" gorm:"type:bigint"`
}

// 创建（元 → 分）
m := core.NewIntMoneyFromFloat(99.99)  // 9999

// 读取
yuan := m.Float64()  // 99.99

// 运算
sum := m1.Add(m2)
diff := m1.Sub(m2)
prod := m.MulInt(3)
quot := m.DivInt(3)

// 解析
m := core.ParseIntMoney(anyValue)
```

### Int（BIGINT 封装）

```go
type Stat struct {
    core.Model
    Count core.Int `json:"count" gorm:"type:bigint"`
}

count := core.Int(42)
n := count.Int64()
m := count.Int()
```

### Date（仅日期，time.Time 封装）

```go
type Schedule struct {
    core.Model
    StartDate core.Date `json:"start_date" gorm:"type:date"`
}

// JSON 序列化为 "2024-01-15"
// 数据库读写自动转换
```

## 3. 分页查询

### 经典分页（总条数 + 页码）

```go
// 新代码推荐
result, err := core.Finds[User](core.FindsParams{Where: whr, DB: db})

// 泛型版本（推荐）
result, err := core.FindPageBy[User](whr, &users)
// result.P, result.L, result.Total, result.Data

// any 版本
result, err := core.FindPage(whr, &users)
// result.P, result.L, result.Total, result.Data (any)
```

### Keyset 游标分页（新列表推荐）

```go
result, err := core.Finds[User](core.FindsParams{
    Where: whr,
    DB: db,
    Mode: core.FindsModeCursor,
    Cursor: &core.CursorSpec{
        Token: token,
        Direction: core.CursorDirectionNext,
        Fields: []string{"created_at", "id"},
        Desc: true,
    },
})
// result.NextCursor / PrevCursor / CursorHasNext / CursorHasPrev
```

`FindsModeCursor` 使用 `(created_at,id)` 或唯一 `id` 的 keyset 比较和 `limit + 1`，不使用 `COUNT`/`OFFSET`。前翻使用 `CursorDirectionPrev`，返回数据仍保持规范排序。字段必须是安全标识符，最后一个字段必须唯一且非空。

### 兼容无 Count 页码分页（非 cursor）

```go
result, err := core.Finds[User](core.FindsParams{Where: whr, DB: db, Mode: core.FindsModeNext})

result, err := core.FindNextBy[User](whr, &users)
// result.P, result.L, result.Next, result.Prev, result.Data

result, err := core.FindNext(whr, &users)
```

`FindsModeNext` 和 `FindNextBy` 仍读取 `p` 并使用 `OFFSET`，仅用于兼容旧调用。

### Where 条件构建

共享 `Where` 对全部列表 API 校验筛选字段及 `asc` / `desc` / `omitFields`。字段仅允许 ASCII 标识符或一层 `table.column`，可附加下述操作符；排序与排除字段只接受逗号分隔的字段字符串，空字符串为 no-op。非法 key、表达式、内嵌排序方向或错误类型返回 `core.ErrInvalidQuery` 并阻止整条查询；`Where` 通过 `tx.Error` 返回错误。业务仍须定义允许查询的字段及权限条件；可信复杂表达式放入 DAO 构造的 GORM scope，不得把请求字符串包装成原始 SQL 或 `core.Expr`。

```go
whr := &core.Map{
    "p":          1,
    "l":          20,
    "desc":       "created_at",
    "status IN":  []int{1, 2},
    "age >":      18,
    "name*":      "tom",
    "^email":     "admin",
    "deleted !=": 1,
}
```

| key 写法 | SQL 语义 |
| -------- | -------- |
| `asc` / `desc` | 排序字段 |
| `field IN` | `IN (?)` |
| `field NOTIN` | `NOT IN (?)` |
| `field > / < / >= / <=` | 比较查询 |
| `field*` | `%value%` 包含 |
| `^field` | `value%` 前缀 |
| `field$` | `%value` 后缀 |
| `field !=` | 不等于 |
| `omitFields` | Omit 排除字段 |

### 简单查询

```go
// Find 最多返回 10000 条
err := core.Find(&users, &whr)
err := core.Find(&users, &whr, db)  // 指定连接
```

## 4. 数据库连接管理

### 多数据库连接

```go
// 默认连接
db := core.Conn()

// 命名连接
chDB := core.Conn("clickhouse")

// 查看连接类型
tp := core.DBType()          // "mysql"
tp := core.DBType("clickhouse")  // "clickhouse"
```

### 配置格式

```yaml
database:
  default:
    type: mysql
    dsn: "user:pass@tcp(127.0.0.1:3306)/db?charset=utf8mb4&parseTime=True"
    max_open_conns: 100
    max_idle_conns: 20
    conn_max_lifetime: 300s
  clickhouse:
    type: clickhouse
    dsn: "clickhouse://default:@127.0.0.1:9000/db?dial_timeout=10s"
```

支持的数据库类型：`mysql`、`pg`、`sqlite`/`sqlite3`、`clickhouse`

### ClickHouse 注意事项

- ⚠️ **禁止使用 `AutoMigrate`** 创建 ClickHouse 表，ORDER BY 不匹配会导致查询全表扫描卡死
- 必须手动写 DDL，指定 `PARTITION BY`、`ORDER BY`、`TTL`
- ClickHouse Go 驱动对 UInt8 列返回 `uint8`，自定义类型的 `Scan()` 需兼容（参考 nt5 clickLogRow 方案）
- `SELECT *` 列顺序可能与 struct 定义不一致，必须显式列出列名

```go
// ✅ 正确：手动 DDL
db.Exec(`CREATE TABLE IF NOT EXISTS click_logs (
    link_id UInt64,
    click_time DateTime,
    ...
) ENGINE = MergeTree()
PARTITION BY toYYYYMM(click_time)
ORDER BY (link_id, click_time)
TTL click_time + INTERVAL 90 DAY`)

// ❌ 错误：AutoMigrate 不适用 ClickHouse
db.AutoMigrate(&entity.ClickLog{})
```

## 5. 事务

```go
err := core.WithTransaction(db, func(tx *core.DB) error {
    if err := tx.Create(&order).Error; err != nil {
        return err  // 自动 Rollback
    }
    if err := tx.Create(&log).Error; err != nil {
        return err  // 自动 Rollback
    }
    return nil  // 自动 Commit
})
```

- 函数返回 `error` → Rollback
- 函数返回 `nil` → Commit
- 函数 panic → Rollback + 记录错误日志

## 6. GORM 表达式

```go
// 原生表达式
db.Where("price > ?", core.Expr("GREATEST(?, 0)", basePrice))

// 在 Map 条件中
whr["amount >"] = core.Expr("?", 100)
```

## 7. ID 生成器

```go
// uid.UID — 12字节短ID（core.Model 默认）
id := core.NewUID()  // 内部自动调用，无需手动

// sid.ID — 雪花ID（core.SModels 默认）
id := core.NewSnID()

// xid.ID — 自定义分布式ID
id := core.NewXID()

// UUID — 32字节hex（core.Models 默认）
id := core.NewUUID()
```

## 禁止事项

- ❌ 不使用 `core.Model` 同时手动定义 `ID` 字段
- ❌ 不用 `AutoMigrate` 创建 ClickHouse 表
- ❌ 不在模型中写业务逻辑
- ❌ 不把密码明文存入数据库
- ❌ 不在 `BeforeCreate` 中执行复杂查询
- ❌ ClickHouse 查询不用 `SELECT *`，必须显式列名

## 输出要求

生成 Model 时必须包含：

1. ✅ 嵌入合适的基础模型（Model / Models / SModels / IModel）
2. ✅ 必要的 GORM 标签和 JSON 标签
3. ✅ 金额使用 `core.Money` 或 `core.IntMoney`
4. ✅ JSON 字段使用 `core.JSON`
5. ✅ ClickHouse 表写手动 DDL


## 数据库资源归属

多应用使用 `app.Conn(name...)` 注入 DAO，DAO 每次操作使用 `db.WithContext(ctx)`；不要在请求中重新查找全局默认连接。
Core 关闭自己创建的数据库池；关闭旧应用不会删除后来应用的同名全局默认。SModels 通过创建回调使用该数据库创建时的雪花生成器，NewDB Session/关联保存也保留归属；相同 node_id 的应用共享序列，避免重复ID。
`core.Conn/DBType/NewModel` 保持进程级兼容，NewModel 的配置以传入 conf 为准，返回 map 为快照。
配置了数据库但初始化失败时，New 保持原签名，Serve/Run 返回脱敏错误且不发布 ready；部分成功的连接会被回收。

## 一主多从与读写分离

每个命名数据库仍以 `dsn` 指定唯一主库；增加非空 `replicas` 列表时默认启用
GORM DBResolver。支持 `mysql`/`mariadb` 和 `pg`/`postgres`/`pgsql`；不跨数据库引擎复制。
省略 `replicas` 或使用空列表保持单库行为。现有 `app.Conn`、`core.Conn` 和 `NewModel` 签名不变。

```yaml
# 此片段替换 database.default；数据库服务器的复制关系须提前建立。
database:
  default:
    type: mysql
    dsn: "${ENV:APP_PRIMARY_DSN}"
    max_open_conns: 100
    max_idle_conns: 20
    conn_max_lifetime: 300s
    # read_policy: primary  # 仅显式选择从库
    replicas:
      - name: replica1
        dsn: "${ENV:APP_REPLICA1_DSN}"
        max_open_conns: 40
      - name: replica2
        dsn: "${ENV:APP_REPLICA2_DSN}"
```

每个从库必须有唯一 `name` 和独立 DSN，不能继承主库 DSN；名称只接受 ASCII 字母、数字、
下划线和连字符，转大写并把连字符转下划线后也不能重复。其余允许字段为
`max_open_conns`、`max_idle_conns`、`conn_max_lifetime`，默认继承主库设置，限制按每个节点的连接池计算。
命名库 `default`、从库 `replica1` 的 DSN 环境覆盖为 `CORE_DATABASE_DEFAULT_REPLICA1_DSN`；
命名库 `analytics` 对应 `CORE_DATABASE_ANALYTICS_REPLICA1_DSN`。扁平单库配置的从库也使用 `DEFAULT`。
环境覆盖优先于从库 `dsn`；主库 `CORE_DATABASE_DSN` 不覆盖从库。

`read_policy` 省略或设为 `replica` 时沿用自动分流。设为 `primary` 时普通查询、原生 SQL、写入和默认事务使用主库。
仅对允许延迟的读取调用 `db.WithContext(ctx).Clauses(core.ReadReplica).Find(&rows)`。在事务开始前指定此子句可选择只读事务的从库，
同时传入 `&sql.TxOptions{ReadOnly:true}`。事务内不会切换连接。无从库时沿用当前连接。每次显式选择随机使用一个从库，
多次查询需要一致快照时使用同一个只读事务。应用启动时可遍历 `core.ReplicaDBs(db)` 给 primary 策略的物理从库分别安装连接池限制。
该策略不注册自动 DBResolver，单独指定 `dbresolver.Read` 不会选择从库。

以下是默认自动分流行为。普通 GORM 查询随机选择一个从库，创建/更新/删除走主库；同一请求的多次查询不保证落在同一从库。
默认 `db.Transaction`/`db.Begin` 从主库开启；事务内部固定连接，必须把 `tx` 传给所有 DAO 操作。
显式 `dbresolver.Read` 开启的事务会固定从库，不应用于读写事务。

```go
// 方法体片段：db := app.Conn() 注入 DAO，ctx 是请求 context。
// 需要 import "gorm.io/plugin/dbresolver"。
err := db.WithContext(ctx).Find(&users).Error // 普通读取：从库
err = db.WithContext(ctx).Clauses(dbresolver.Write).First(&order, "id = ?", id).Error
err = db.WithContext(ctx).Clauses(dbresolver.Write).Transaction(func(tx *core.DB) error {
    // 所有读写使用 tx。
    return tx.Create(&order).Error
})
```

余额/权限/幂等判断、写后立即读取、迁移及复杂原生 SQL 必须显式使用 `dbresolver.Write`。
GORM `clause.Locking` 查询走主库；Raw SQL 由插件按语句形态判断，复杂锁定语法、CTE、存储过程等不依赖自动识别。
从库存在复制延迟，自动路由不提供跨请求读己之写或多次查询一致快照保证。

初始化要求主库及所有配置的从库均能成功连接；失败不发布本次数据库集合，回收已创建的连接池。
运行期间随机选择从库，不做健康摘除、延迟探测、读失败回主或结果未知请求重试。
Core 不配置数据库复制，也不选主/提升从库；这些由数据库集群管理负责。
应用退出自动关闭全部池；手动管理 `NewModel` 返回连接时使用 `core.CloseDB(db)`，
不要仅用 `db.DB().Close()` 关闭主库。CloseDB 对 Core 管理的连接幂等；Session 共享池，关闭会影响同源 Session。

注意：既有 `core.WithTransaction` 不调用 Begin，只提交/回滚传入的事务；新代码使用上面的 GORM Transaction。

验证：`model_replica_test.go` 包含独立文件的路由/事务/资源关闭回归。
可选真实驱动测试 `TestModelReplicaDatabaseIntegration` 接受
`CORE_TEST_MYSQL_PRIMARY_DSN`/`CORE_TEST_MYSQL_REPLICA_DSN`，以及对应 `MARIADB`、`PG` 前缀。
只执行 `SELECT 1`，验证连接装配，不验证复制、复制延迟或集群故障切换。

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
    <img src="assets/logo.svg" alt="BangDB" height="80">
  </picture>
</p>

# BangDB

Go로 작성된 **경량 임베디드 관계형 데이터베이스**입니다. 외부 의존성 0개, 단일 파일 저장, 프로젝트에 라이브러리로 바로 넣어 쓰는 것을 목표로 합니다 (SQLite와 같은 사용 방식).

- 순수 Go, 표준 라이브러리만 사용 (`go.mod`에 require 없음)
- 단일 파일 + WAL(`<파일>-wal`) 기반 **원자적·내구성 있는 커밋과 크래시 복구**, 페이지 체크섬, 무결성 검사(`IntegrityCheck`)
- `:memory:` 인메모리 모드
- SQL (SQLite와 같은 규칙, 결과를 SQLite와 대조해 검증): `CREATE/DROP TABLE`, `CREATE TABLE … AS SELECT`, `ALTER TABLE`(컬럼 추가·이름 변경·삭제, 기본값·`NOT NULL` 변경, `RENAME TO`), `CREATE [UNIQUE] INDEX`(복합·부분 `WHERE`·식 `(lower(email))`·`COLLATE`), `CREATE TRIGGER`, `CREATE [OR REPLACE] VIEW`, `CREATE TEMP TABLE/VIEW/TRIGGER`, `INSERT/SELECT/UPDATE/DELETE/VALUES`, `GROUP BY/HAVING`, `ORDER BY`, `LIMIT/OFFSET`, `DISTINCT`, `CASE`, `IN`, `ANY`/`ALL (서브쿼리)`, `BETWEEN`, `LIKE`/`GLOB`/`REGEXP`, 행 값 `(a, b) = (1, 2)`, `COLLATE`, `EXPLAIN`, `VACUUM [INTO 파일]`
  - 조인: `INNER`/`LEFT`/`RIGHT`/`FULL`/`CROSS`, `ON`·`USING`·`NATURAL`, 괄호 조인, `LATERAL (SELECT …)`
  - 소계: `GROUP BY ROLLUP (…)`/`CUBE (…)`/`GROUPING SETS (…)`, `WITH ROLLUP`, `GROUPING()`
  - `UPDATE … FROM`, `UPDATE`/`DELETE … ORDER BY … LIMIT`, `INSERT … DEFAULT VALUES`
  - 서브쿼리(스칼라·`EXISTS`·`IN (SELECT)`·`FROM (SELECT)`, 상관 포함), `UNION [ALL]`/`INTERSECT`/`EXCEPT`
  - CTE: `WITH name [(cols)] AS (…)`, 재귀 `WITH RECURSIVE`(트리·그래프 탐색, 수열 생성, 서로를 참조하는 상호 재귀) — `SELECT`/`INSERT`/`UPDATE`/`DELETE` 앞, 서브쿼리·뷰 안
  - 테이블 값 함수: `json_each`, `json_tree`, `generate_series` — 왼쪽 테이블의 컬럼을 인수로 받음(`FROM posts p, json_each(p.tags) j`)
  - **온톨로지·그래프**: `CREATE CLOSURE`(계층의 조상·자손을 자동 유지하는 폐포 테이블, 다중 상속 지원), `graph_walk`/`graph_path`(관계를 따라 닿는 노드·최단 경로), 뷰·CTE에 조건 push-down — [docs/ONTOLOGY.md](docs/ONTOLOGY.md)
  - UPSERT(`ON CONFLICT … DO NOTHING / DO UPDATE`, 여러 절·식 대상 가능), `INSERT`/`UPDATE OR IGNORE/REPLACE/FAIL/ABORT/ROLLBACK`, `INSERT … SELECT`, `RETURNING`
  - 제약: 복합 `PRIMARY KEY`/`UNIQUE`, `NOT NULL`, `DEFAULT`, `CHECK`, `FOREIGN KEY`(`CASCADE`/`SET NULL`/`SET DEFAULT`/`RESTRICT`, `DEFERRABLE INITIALLY DEFERRED`), 제약마다 정하는 충돌 처리(`UNIQUE ON CONFLICT IGNORE` 등)
  - 생성 컬럼: `total DECIMAL(12,2) GENERATED ALWAYS AS (price * qty) STORED`
  - 파라미터: `?`, `?N`, `:name`, `@name`, `$name`
  - 집계의 `FILTER (WHERE …)`·`ORDER BY`, 윈도우 함수(`ROWS`/`RANGE`/`GROUPS` 프레임, `EXCLUDE`, 이름 있는 윈도 `WINDOW w AS (…)`), JSON·JSONB 함수(JSON5 입력 포함)와 `->`/`->>` 연산자
  - Go로 만든 함수·집계 등록: `db.CreateFunction`, `db.CreateAggregate`
  - 트리거: `CREATE TRIGGER … BEFORE|AFTER|INSTEAD OF INSERT|UPDATE [OF cols]|DELETE ON t [WHEN cond] BEGIN … END`, `NEW`/`OLD`, `RAISE(ABORT, '메시지')`·`FAIL`·`ROLLBACK`·`IGNORE`. `INSTEAD OF`로 뷰에 쓰기 가능. 트리거가 자기 자신을 다시 부르게 하려면 `PRAGMA recursive_triggers = on`(연결마다)
- B+트리 기반 테이블/인덱스(삭제 시 병합, 긴 키 지원), 비용 기반 접근 경로 선택: rowid·인덱스 동등/범위/IN, OR → 인덱스 합집합, 인덱스 순서로 ORDER BY 생략, 해시 조인, covering index, `ANALYZE` 통계 기반 조인 순서
- 디코드된 노드 캐시·플랜 캐시, 메모리 한도를 넘는 정렬·그룹핑은 임시 파일로 처리
- 교체 가능한 저장 방식 인터페이스(`internal/store`, `CREATE TABLE … USING <kind>`) — 기본은 B+트리, **`USING memory`** 인메모리 테이블, **`USING timeseries`** 시계열 테이블
- 트랜잭션: `BEGIN/COMMIT/ROLLBACK`, `SAVEPOINT`/`RELEASE`/`ROLLBACK TO`, 문장 단위 원자성, **스냅샷 읽기** — 읽기와 쓰기가 서로를 기다리지 않음
- 스트리밍 결과 커서, `context` 기반 쿼리 취소·타임아웃, 그룹 커밋
- **온라인 백업**(서비스 중단 없이 일관된 백업 파일 생성)과 **primary → replica 미러링**(읽기 스케일 아웃, 자동 재접속, 장애 조치 승격)
- `database/sql` 드라이버(`bangdb`) 및 대화형 CLI 제공, **서버 모드**(TCP/TLS, 인증, `bangdb://` DSN)
- 운영: `db.Stats()`, 슬로우 쿼리 훅, `EXPLAIN ANALYZE`, SQL 덤프·SQLite 덤프 가져오기·CSV, **저장 데이터 암호화**(AES-256-XTS), 반동기 복제·펜싱·**특정 시점 복구(PITR)**

## 설치

```bash
go get github.com/knoxxr/bangdb
```

안드로이드 앱에 내장: [docs/ANDROID.md](docs/ANDROID.md) (`.aar`, Kotlin/Java API `com.knoxxr.bangdb`).

## 사용법

### 네이티브 API

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/knoxxr/bangdb"
)

func main() {
	db, err := bangdb.Open("app.db") // 인메모리: bangdb.Open(":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			id    INTEGER PRIMARY KEY,
			name  TEXT NOT NULL,
			email TEXT UNIQUE,
			age   INT DEFAULT 0
		);
		CREATE INDEX IF NOT EXISTS idx_users_age ON users (age);
	`)
	if err != nil {
		log.Fatal(err)
	}

	res, _ := db.Exec(`INSERT INTO users (name, email, age) VALUES (?, ?, ?)`, "kim", "kim@example.com", 31)
	fmt.Println("new id:", res.LastInsertID)

	// 트랜잭션: fn이 nil을 반환하면 커밋, 에러면 롤백
	err = db.Update(func(tx *bangdb.Tx) error {
		_, err := tx.Exec(`UPDATE users SET age = age + 1 WHERE id = ?`, res.LastInsertID)
		return err
	})

	// 결과는 스트리밍됩니다. 끝까지 읽지 않을 때는 반드시 Close 하세요.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, `SELECT id, name, age FROM users WHERE age > ? ORDER BY age DESC`, 20)
	if err != nil {
		log.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		var age int
		rows.Scan(&id, &name, &age)
		fmt.Println(id, name, age)
	}
	if err := rows.Err(); err != nil { // 예: 타임아웃
		log.Fatal(err)
	}

	var count int
	db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count)
}
```

### 스키마 마이그레이션

```go
applied, err := db.Migrate(ctx, []bangdb.Migration{
    {Version: 1, SQL: `CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT)`},
    {Version: 2, SQL: `ALTER TABLE users ADD COLUMN email TEXT`},
    {Version: 3, Func: func(tx *bangdb.Tx) error { _, err := tx.Exec(`UPDATE users SET email = ''`); return err }},
})
```

`PRAGMA user_version`에 마지막으로 적용한 버전이 기록되고, 각 단계는 자기 트랜잭션에서 실행되어 실패하면 그 단계만 취소됩니다. 그 밖의 `PRAGMA`: `table_info(t)`, `table_xinfo(t)`, `index_list(t)`, `index_info(i)`, `foreign_key_list(t)`, `foreign_key_check`, `defer_foreign_keys`, `recursive_triggers`, `table_list`, `schema`, `integrity_check`, `foreign_keys`, `journal_mode`, `page_count`, `page_size`, `function_list` 등(`PRAGMA pragma_list`가 전부 보여 줌). SQLite 전용 설정(`synchronous`, `cache_size` 등)은 받아들이고 무시합니다.

질의로도 읽을 수 있습니다: `SELECT name, sql FROM sqlite_schema WHERE type = 'table'`(`sqlite_master`도 같음), `SELECT name FROM pragma_table_info('users')`.

### 사용자 함수

```go
// 함수: 인수는 nil, int64, float64, string, []byte, Decimal. 인수 개수 -1은 제한 없음
db.CreateFunction("slug", 1, func(args []any) (any, error) {
	s, _ := args[0].(string)
	return strings.ReplaceAll(strings.ToLower(s), " ", "-"), nil
})
db.Query(`SELECT slug(title) FROM posts`)

// 집계: 그룹마다 새 값을 만듦. 윈도우 함수로도 동작
db.CreateAggregate("product", 1, func() bangdb.Aggregate { return &product{1} })

type product struct{ p float64 }

func (a *product) Step(args []any) error {
	if n, ok := args[0].(int64); ok {
		a.p *= float64(n)
	}
	return nil
}
func (a *product) Result() (any, error) { return a.p, nil }
```

함수는 파일에 저장되지 않으므로 `Open`할 때마다 등록합니다. 내장 함수는 바꿀 수 없고, 등록한 함수는 `CHECK`·생성 컬럼·인덱스에 쓸 수 없습니다.

### Prepared statement

```go
get, _ := db.Prepare("SELECT name FROM users WHERE id = ?") // 파싱 1회, 플랜 보관 (동시 사용 가능)
var name string
get.QueryRow(42).Scan(&name)
```

### database/sql 드라이버

```go
import (
	"database/sql"
	_ "github.com/knoxxr/bangdb/driver"
)

db, err := sql.Open("bangdb", "app.db")
```

같은 `*sql.DB`의 모든 커넥션은 하나의 엔진 인스턴스를 공유합니다 (`:memory:`도 커넥션 간 공유됨).

### 백업과 미러링

```go
db.Backup("backup.db")   // 온라인 백업 (결과는 그대로 열 수 있는 DB 파일)

// primary
p := replication.NewPrimary(db, replication.PrimaryOptions{Token: "secret"})
go p.ListenAndServe(":7070")

// replica (다른 서버): 처음엔 스냅샷을 받고, 이후 커밋을 실시간 미러링
rdb, _ := bangdb.Open("replica.db")
r := replication.StartReplica(rdb, "primary:7070", replication.ReplicaOptions{Token: "secret"})
rdb.Query("SELECT ...")   // 읽기 분산; 쓰기는 ErrReadOnly
r.Promote()               // 장애 조치: 쓰기 가능한 primary로 승격
```

자세한 내용: [docs/REPLICATION.md](docs/REPLICATION.md)

### 서버 모드 (여러 프로세스가 공유할 때)

```go
// 서버: DB를 연 프로세스가 TCP/TLS로 제공
srv := server.New(db, server.Options{Password: "s3cret", MaxConns: 100, IdleTimeout: 10 * time.Minute})
go srv.ListenAndServe("127.0.0.1:7432") // 또는 ListenAndServeTLS(addr, tlsConfig)

// 클라이언트: 직접
c, _ := client.Dial(ctx, "db.internal:7432", &client.Options{User: "app", Password: "s3cret"})
rows, _ := c.Query(ctx, "SELECT id, name FROM users WHERE age > ?", 30)

// 클라이언트: database/sql (커넥션 풀)
sdb, _ := sql.Open("bangdb", "bangdb://app:s3cret@db.internal:7432?tls=1")
```

- 연결마다 세션 하나: `BEGIN/COMMIT`이 그대로 동작하고, 연결이 끊기면 열린 트랜잭션은 롤백됩니다. 결과는 스트리밍되며 `Rows.Close`나 `ctx` 취소가 서버의 실행 중인 문장을 중단합니다. 오류 종류는 유지됩니다(`errors.Is(err, bangdb.ErrConstraint)` 등).
- 인증은 비밀번호 또는 `Options.Authenticate(user, password)` 콜백, 암호화는 TLS. 루프백 왕복 지연은 단건 조회 약 44 µs.
- CLI: `bangdb -listen :7432 -password s3cret [-tls-cert c.pem -tls-key k.pem] app.db`, 원격 셸 `bangdb -connect bangdb://app:s3cret@host:7432`.

### HTTP/JSON API (다른 언어·브라우저·웹 도구용)

```bash
bangdb -http :18080 -password s3cret [-http-cors https://admin.example.com] [-http-readonly] app.db
```

```bash
curl -H 'Authorization: Bearer s3cret' -d '{"sql":"INSERT INTO users (name) VALUES (?)","args":["kim"]}' localhost:18080/exec
curl -H 'Authorization: Bearer s3cret' -d '{"sql":"SELECT * FROM users WHERE id = :id","args":{"id":1}}' localhost:18080/query
curl -H 'Authorization: Bearer s3cret' -d '{"statements":[{"sql":"..."},{"sql":"..."}]}' localhost:18080/batch
```

| 엔드포인트 | 내용 |
|---|---|
| `POST /query` | SELECT·EXPLAIN만. `{"columns","types","rows"}`를 스트리밍으로 반환 |
| `POST /exec` | 모든 문장. `{"rowsAffected","lastInsertId"}` (+ RETURNING이면 `columns`,`rows`) |
| `POST /batch` | 여러 문장을 **한 트랜잭션**으로 (하나라도 실패하면 전부 취소, 실패 위치 `statement`) |
| `GET /health`, `GET /stats` | 상태·버전, `db.Stats()` |
| `/v1/health`, `/v1/tables`, `/v1/tables/{name}`, `POST /v1/query`, `/v1/stats` | [BangDB Manager](https://github.com/knoxxr/BangDB.Manager)의 "BangDB (Go)" 연결이 쓰는 API. `/v1/query`는 `{"sql","args","mode":"auto|exec|query","limit"}` → `{"columns","types","rows","rows_affected","last_insert_id","truncated","ms"}`, 스크립트 안의 `BEGIN…COMMIT` 가능, BLOB은 `{"blob":…}`. `/v1/health`는 인증 없이 버전만 |

- 인자는 배열(`?`) 또는 객체(`:name`). 값: `null`, 숫자(정수는 정확히 유지), 문자열, `true/false`(1/0), BLOB은 `{"$blob":"<base64>"}`(결과도 같은 형식).
- HTTP Basic은 계정 파일 사용자, 또는 **아무 사용자 이름 + `-password` 값**(관리자)으로 인증됩니다(BangDB Manager가 이렇게 보냄).
- 오류는 `{"error","code"}` + HTTP 상태: 400 SQL 오류, 401 인증, 403 읽기 전용, 409 제약 위반, 499 중단, 503 쓰기 락 대기 초과.
- 요청마다 독립(세션 없음)이라 `BEGIN/COMMIT`은 쓸 수 없고 트랜잭션은 `/batch`로. 성능·세션이 필요하면 바이너리 프로토콜(`-listen`)을 쓰세요. `-tls-cert/-tls-key`를 주면 HTTPS. Go에서는 `httpapi.New(db, opts)`를 `http.Handler`로 붙일 수 있습니다.

### 저장 데이터 암호화

```go
key := loadKeyFromKMS() // 32바이트 무작위 키 (DB 밖에 보관)
db, err := bangdb.OpenWithOptions("app.db", &bangdb.Options{EncryptionKey: key})
// 키 없이 열면 bangdb.ErrEncrypted, 다른 키면 bangdb.ErrWrongKey
db.BackupWithKey(ctx, "rekeyed.db", newKey) // 다른 키(또는 nil = 평문)로 복사 → 암호화·해제·키 교체
```

- 데이터 파일과 WAL의 모든 페이지(헤더 페이지 0 제외)를 **AES-256-XTS**(디스크 암호화 표준, 페이지 번호가 tweak)로 암호화합니다. 메모리 안의 페이지와 복제 스트림은 평문이며, 백업·VACUUM은 같은 키를 유지합니다. 복제본은 자기 키(또는 평문)를 따로 가질 수 있습니다.
- 헤더 페이지에는 페이지 수·루트·커밋 번호·DB ID와 키 확인 값만 평문으로 남습니다(테이블 데이터·스키마 없음).
- 무결성: 암호화된 페이지 안의 CRC가 잘못된 키·손상을 검출하지만 **암호학적 MAC은 아닙니다**(XTS는 위·변조 방지를 보장하지 않음). 디스크에서 읽는 페이지는 복호화 비용이 더해집니다(캐시 적중 시 없음).
- 키 관리(KMS, 패스프레이즈에서 키 유도)는 애플리케이션 몫입니다.

### 덤프·이관

```go
f, _ := os.Create("backup.sql")
db.Dump(ctx, f)                         // 스냅샷에서 SQL 스크립트로 (쓰기 차단 없음)

res, err := db.ImportSQL(ctx, file)     // Dump 결과 또는 SQLite `.dump` 결과를 한 트랜잭션으로 가져오기
n, err := db.ImportCSV(ctx, "people", csvFile, &bangdb.CSVOptions{Create: true}) // 헤더 행으로 컬럼 매칭
n, err = db.ExportCSV(ctx, w, nil, "SELECT * FROM people WHERE age > ?", 30)
```

- `ImportSQL`은 SQLite 덤프를 그대로 받습니다: `PRAGMA`/`BEGIN`/`COMMIT` 무시, `sqlite_sequence`로 AUTOINCREMENT 값 복원, 부모보다 먼저 만든 자식 테이블은 부모가 생길 때까지 대기, `WITHOUT ROWID`/`STRICT` 제거. 트리거는 데이터를 넣은 뒤 만들고, BangDB에 없는 기능이나 없는 테이블을 쓰는 뷰·트리거는 건너뛰어 결과(`Skipped`)에 표시. 외래 키는 마지막에 한 번 검사하며, 실패하면 아무것도 반영하지 않습니다.
- CLI: `.dump [FILE]`, `.read FILE`, `.import FILE TABLE`, `.export FILE QUERY`.

### 설정 파일·환경 변수 (CLI·서버 운영)

모든 옵션은 명령줄 플래그(`-cache-size`), 환경 변수(`BANGDB_CACHE_SIZE`), 설정 파일(`-config bangdb.conf` 또는 `BANGDB_CONFIG`) 중 어디서든 줄 수 있습니다. 우선순위는 **플래그 > 환경 변수 > 설정 파일 > 기본값**.

```ini
# bangdb.conf
database            = /var/lib/bangdb/app.db
listen              = :7432
http                = :18080
http_cors           = https://admin.example.com
password_file       = /etc/bangdb/password       # 비밀번호를 프로세스 목록에 노출하지 않음
encryption_key_file = /etc/bangdb/db.key         # 32바이트 키(원시 또는 hex)
tls_cert            = /etc/bangdb/cert.pem
tls_key             = /etc/bangdb/key.pem
query_timeout       = 30s                        # 서버 모드 기본 60s, 0이면 제한 없음
busy_timeout        = 5s
slow_query          = 500ms                      # 느린 문장을 stderr에 기록
cache_size          = 256MB
max_conns           = 200
idle_timeout        = 10m
http_max_concurrent = 64
```

```bash
bangdb -config bangdb.conf                # 서버 실행
bangdb -config bangdb.conf -print-config  # 적용된 설정 확인 (비밀 값은 가림)
```

- 서버 모드(`listen`/`http`)에서는 `query_timeout`을 지정하지 않으면 **60초**가 적용되어, 폭주 쿼리 하나가 서버를 붙잡지 못합니다. HTTP 서버는 헤더 10초·요청 60초·유휴 2분 제한이 기본입니다.
- 비밀번호 없이 서버를 띄우면 경고를 출력합니다.
- 같은 DB 파일은 한 프로세스만 열 수 있습니다(리눅스·macOS·**Windows** 모두 파일 잠금, 두 번째 열기는 `bangdb.ErrLocked`).

### 계정·권한, 모니터링, 정기 백업, 웹 콘솔 (서버 운영)

```bash
bangdb -add-user app:write -users-file users      # 비밀번호를 입력받아 해시로 저장 (역할: read / write / admin)
bangdb -add-user report:read -users-file users
```

```ini
# bangdb.conf
users_file      = /etc/bangdb/users      # 서버(-listen)와 HTTP API 모두 적용
http            = :18080                 # 브라우저로 http://서버:18080/ → 웹 콘솔
backup_dir      = /var/backups/bangdb    # 시작 시 1회 + 주기적으로 백업, 열어서 무결성 검사까지
backup_interval = 6h
backup_keep     = 28
log_format      = json                   # 접속·인증 실패·요청·느린 쿼리·백업 결과를 stderr로
```

| 역할 | 허용 |
|---|---|
| `read` | SELECT, EXPLAIN, PRAGMA 조회 |
| `write` | + INSERT/UPDATE/DELETE, 트랜잭션, 자기 연결의 TEMP 객체(`CREATE TEMP …`, `DROP TABLE temp.t`) |
| `admin` | + CREATE/DROP/ALTER, VACUUM, ANALYZE, PRAGMA 설정 |

- 계정 파일에는 비밀번호 대신 PBKDF2-SHA256 해시만 저장됩니다. 클라이언트는 `bangdb://app:비밀번호@host:7432`, HTTP는 Basic 인증(`curl -u app:비밀번호`). `password`(토큰)는 관리자 권한으로 함께 쓸 수 있습니다.
- `GET /metrics`: Prometheus 형식(커밋·오류·락 대기·WAL·체크포인트·캐시·스냅샷 지연·서버 연결 수 등).
- 웹 콘솔(`/`): SQL 실행(Ctrl+Enter), 테이블 목록, 상태. 콘솔 페이지 자체는 데이터가 없고, 실행은 로그인한 계정의 권한으로만 됩니다. 끄려면 Go에서 `httpapi.Options{NoConsole: true}`.
- Go에서는 `db.StartBackups(bangdb.BackupSchedule{...})`, `db.VerifyBackup(ctx, path)`.

### 관측성

```go
db, _ := bangdb.OpenWithOptions("app.db", &bangdb.Options{
    SlowQueryThreshold: 200 * time.Millisecond,
    OnSlowQuery: func(q bangdb.SlowQuery) { log.Printf("slow %s %v: %s", q.Duration, q.Args, q.SQL) },
})
s := db.Stats() // 문장·오류·슬로우 수, 커밋 수와 누적 시간, 쓰기 락 대기, WAL 크기, 체크포인트,
                // 페이지/노드 캐시 적중, 열린 스냅샷과 그 지연(커밋 수), 열린 커서
```

- `EXPLAIN ANALYZE SELECT …`: 쿼리를 실제로 실행하고 조인 단계별 `loops`(스캔 횟수)·`scanned`(본 행)·`rows`(조건 통과 행)와 결과 행 수·실행 시간을 보여 줍니다 (SELECT만).
- CLI에서는 `.stats`.

### CLI

```bash
go install github.com/knoxxr/bangdb/cmd/bangdb@latest

bangdb app.db                         # 대화형 셸 (.help, .tables, .schema, .timer on, .backup FILE, .check)
bangdb -serve :7070 app.db            # primary로 replica 접속 허용
bangdb -replica-of host:7070 r.db     # 읽기 전용 replica (.repl 상태, .promote 승격)
bangdb app.db "SELECT COUNT(*) FROM users"
bangdb app.db ".mode json" "SELECT * FROM users"   # 점 명령을 SQL 앞에 줄 수 있음
cat schema.sql | bangdb app.db
```

- **줄 편집·히스토리·자동 완성** (터미널에서 실행할 때): 방향키·Home/End·Ctrl-A/E/K/U/W로 줄을 고치고, ↑/↓로 이전에 입력한 줄을 불러오고, Tab으로 테이블·컬럼 이름과 SQL 키워드·점 명령을 완성합니다(후보가 여럿이면 Tab을 한 번 더 눌러 목록 표시, `users.` 뒤에서는 그 테이블의 컬럼). Ctrl-C는 입력 중인 줄을 버리고 Ctrl-D는 종료합니다. 입력한 줄은 홈 디렉터리의 `.bangdb_history`에 남습니다 — 파일을 바꾸려면 `-history 경로`(또는 `BANGDB_HISTORY`), 남기지 않으려면 `-history off`. 외부 라이브러리 없이 구현했고 Linux·macOS·FreeBSD·Windows 콘솔에서 동작합니다. 파이프 입력이나 그 밖의 환경에서는 이전처럼 한 줄씩 읽습니다.
- **출력 형식**: `.mode table`(기본) `| list | csv | json | line`, `.headers on|off`(list·csv의 컬럼 이름 줄), `.output FILE`(결과를 파일로, 인수 없이 다시 화면으로). 표 형식은 한글 같은 전각 문자의 폭을 맞춥니다.
- **원격 셸**(`-connect bangdb://…`)에서도 `.tables`, `.schema [이름]`, `.mode`, `.headers`, `.output`을 쓸 수 있습니다(`PRAGMA table_list`, `PRAGMA schema` 사용).

```
bangdb> EXPLAIN SELECT * FROM users u JOIN orders o ON o.user_id = u.id WHERE u.id = 1;
plan
------------------------------------------------
SEARCH users USING ROWID (rowid=?)
  SEARCH orders USING INDEX idx_orders_user (user_id=?)
```

## 인메모리 테이블

```sql
CREATE TABLE sessions (token TEXT PRIMARY KEY, user_id INT, hits INT) USING memory;
```

- 행과 인덱스를 페이지가 아닌 메모리 자료구조에 보관합니다. 쓰기가 2.6~5배 빠르고 메모리 사용량이 B+트리(`:memory:`)의 약 40%입니다.
- 트랜잭션·롤백·스냅샷 읽기·인덱스·조인·FK는 일반 테이블과 같습니다.
- **데이터는 프로세스가 살아 있는 동안만** 유지됩니다(MySQL MEMORY 엔진과 같음). 테이블 정의는 남고 재시작하면 빈 테이블이 됩니다. 백업·복제 대상이 아닙니다.
- `USING memory WITH (persist = true)`: 정상 종료(`Close`) 때 행을 `<파일>-mem`에 저장하고 다음 `Open`에서 복원합니다(인덱스 포함, DB가 암호화돼 있으면 파일도 암호화). 그 사이 DB가 바뀌었거나(예: 크래시 후 복구) 비정상 종료했다면 복원하지 않습니다 — 캐시를 재시작 후에도 따뜻하게 유지하는 용도.
- 일반 테이블이 메모리 테이블을 외래 키로 참조할 수는 없습니다(반대는 가능).
- 보존이 필요하면 `INSERT INTO 일반테이블 SELECT * FROM 메모리테이블`로 저장하세요. `:memory:` DB 전체는 `db.Backup(path)`로 파일에 저장할 수 있습니다(메모리 테이블 제외).

## 시계열 테이블

```sql
CREATE TABLE cpu (ts INTEGER NOT NULL, host TEXT, usage REAL)
  USING timeseries WITH (time_column = ts, time_unit = 's', retention = '30 days');

INSERT INTO cpu VALUES (unixepoch('now'), 'web-1', 42.5);

SELECT time_bucket('5 minutes', ts) AS t, host, avg(usage)
FROM cpu WHERE ts >= unixepoch('now', '-1 hour')
GROUP BY t, host ORDER BY t;
```

- 행이 시간 순으로 저장되어 시간 조건과 `ORDER BY ts`가 범위 스캔으로 처리됩니다(`EXPLAIN`: `USING TIME RANGE`).
- 오래된 행은 열 단위로 압축된 블록으로 저장됩니다(일반 테이블 대비 약 1/5 크기).
- `retention`을 주면 가장 최근 데이터 시각 기준으로 보존 기간이 지난 블록이 자동 삭제됩니다. 시간 조건만 있는 `DELETE`도 블록 단위로 빠르게 처리됩니다.
- 옵션: `time_column`(필수, INTEGER epoch), `time_unit`(`s`·`ms`·`us`), `retention`(`'30 days'` 등), `block_rows`(기본 1024).
- 제약: 보조 인덱스·PRIMARY KEY·UNIQUE를 둘 수 없습니다. 태그(호스트 등) 조건은 시간 범위 안에서 거릅니다.
- 일반 테이블과 똑같이 트랜잭션·조인·백업·복제가 됩니다.

## 데이터 타입

| 선언 타입 (예)                                  | 저장 타입 |
|-------------------------------------------------|-----------|
| `INTEGER`, `INT`, `BIGINT`, `BOOLEAN`           | INTEGER (int64) |
| `DECIMAL(p,s)`, `NUMERIC(p,s)` (자릿수 명시)     | **DECIMAL** (정확한 십진수, 최대 18자리) |
| `REAL`, `FLOAT`, `DOUBLE`, `NUMERIC`, `DECIMAL` (자릿수 없음) | REAL (float64) |
| `TEXT`, `VARCHAR(n)`, `CHAR`, `DATE`, `TIMESTAMP`, `JSON`, `UUID` | TEXT |
| `BLOB`, `BINARY`, `BYTEA`                       | BLOB |
| (타입 생략)                                     | ANY (변환 없음) |

- 값은 컬럼 타입으로 **손실 없는 경우에만** 변환됩니다 (`'42'` → INT 42는 허용, `1.5` → INT는 에러).
- `INTEGER PRIMARY KEY`는 rowid 자체입니다 (생략 시 자동 증가). 그 외 PK는 자동 UNIQUE 인덱스가 생성됩니다.
- 모든 테이블에 숨은 `rowid` 컬럼이 있습니다.
- Go `time.Time`은 TEXT(RFC3339) 로 저장되고 `Scan(&t)`로 다시 읽을 수 있습니다.
- **금액은 `DECIMAL(p,s)`로**: `0.1 + 0.2`가 정확히 `0.30`이 됩니다(REAL은 `0.30000000000000004`). 저장 시 소수 `s`자리로 반올림(0.5는 0에서 먼 쪽)하고, 전체 `p`자리를 넘으면 오류입니다. DECIMAL끼리·정수·짧은 실수 리터럴과의 연산과 `SUM`/`AVG`는 정확하게 계산되고, 나눗셈은 소수 6자리를 더해 반올림합니다. Go에서는 `bangdb.Decimal`(`Scan(&d)`, `ParseDecimal("12.50")`), `database/sql`에서는 정확한 문자열로 읽힙니다. 이전 버전에서 만든 `DECIMAL(p,s)` 컬럼은 REAL 그대로입니다.

## 함수

- 집계: `COUNT(*)`, `COUNT([DISTINCT] x)`, `SUM`, `AVG`, `MIN`, `MAX`, `TOTAL`, `GROUP_CONCAT`/`STRING_AGG`, `MEDIAN`, `PERCENTILE`, `PERCENTILE_CONT`, `PERCENTILE_DISC`, `STDDEV[_SAMP|_POP]`, `VARIANCE`/`VAR_SAMP`/`VAR_POP`, `BIT_AND/OR/XOR`, `BOOL_AND/OR`, `EVERY`. 모든 집계에 `FILTER (WHERE …)`와 인수 뒤 `ORDER BY`를 붙일 수 있음: `group_concat(name, ', ' ORDER BY name) FILTER (WHERE active)`
- 문자열: `LOWER`, `UPPER`, `LENGTH`, `OCTET_LENGTH`, `SUBSTR`, `LEFT`, `RIGHT`, `TRIM/LTRIM/RTRIM`, `LPAD`, `RPAD`, `REPLACE`, `INSTR`, `CONCAT`, `CONCAT_WS`, `REPEAT`, `REVERSE`, `SPLIT_PART`, `STARTS_WITH`, `FORMAT`/`PRINTF`, `QUOTE`, `CHAR`, `UNICODE`, `HEX`, `UNHEX`, `REGEXP_LIKE/SUBSTR/REPLACE`(Go 정규식)
- 숫자: `ABS`, `SIGN`, `ROUND`, `CEIL`, `FLOOR`, `TRUNC`, `MOD`, `POWER`, `SQRT`, `EXP`, `LN`, `LOG`, `LOG2`, `LOG10`, `PI`, `DEGREES`, `RADIANS`, 삼각·쌍곡선 함수, `RANDOM`
- 그 밖: `COALESCE`, `IFNULL`, `NULLIF`, `IIF`, `MIN/MAX(a, b, ...)`(`LEAST`/`GREATEST`), `TYPEOF`, `CAST(x AS type)`, `UUID()`(`GEN_RANDOM_UUID`), `RANDOMBLOB`, `ZEROBLOB`, `MD5`, `SHA1`, `SHA256`, `CHANGES`, `TOTAL_CHANGES`, `LAST_INSERT_ROWID`
- 날짜: `date`, `time`, `datetime`, `strftime`, `julianday`, `unixepoch`, `timediff`, `time_bucket`, `CURRENT_TIMESTAMP`, `CURRENT_DATE`, `CURRENT_TIME`, `NOW()`. 수식어는 SQLite와 같음(`'+1 day'`, `'+01:30'`, `'start of month'`, `'weekday N'`, `'ceiling'`, `'floor'`, `'unixepoch'`, `'auto'`, `'subsec'`, `'localtime'`, `'utc'` 등)
- 윈도우: `ROW_NUMBER`, `RANK`, `DENSE_RANK`, `PERCENT_RANK`, `CUME_DIST`, `NTILE`, `LAG`, `LEAD`, `FIRST_VALUE`, `LAST_VALUE`, `NTH_VALUE`, 그리고 모든 집계 함수(`SUM(x) OVER (…)`). 프레임은 `ROWS`·`RANGE`(숫자 오프셋 포함)·`GROUPS`와 `EXCLUDE CURRENT ROW/GROUP/TIES`. 이름 있는 윈도: `SELECT sum(x) OVER w, avg(x) OVER w FROM t WINDOW w AS (ORDER BY id)`. 그룹 질의 위에서도 동작(`RANK() OVER (ORDER BY SUM(x) DESC)`)
- JSON (문서는 TEXT): `json`, `json_valid`, `json_type`, `json_extract`, `json_array_length`, `json_array`, `json_object`, `json_set/insert/replace/remove`, `json_array_insert`, `json_patch`, `json_quote`, `json_pretty`, `json_error_position`, 집계 `json_group_array/json_group_object`, 연산자 `doc -> 'path'`(JSON) / `doc ->> 'path'`(SQL 값). 경로는 `$.a.b[0]`, `$[#-1]`, `$."키"`; `->`의 오른쪽은 `'$…'` 경로·키 이름·배열 번호. JSON 함수나 `->`의 결과를 다른 JSON 생성 함수에 넣으면 문자열이 아니라 JSON으로 들어감
- 비교 규칙: `COLLATE NOCASE`(유니코드 대소문자 무시), `RTRIM`, `BINARY` — 컬럼에 지정하면 인덱스도 같은 규칙을 따름. 인덱스에만 따로 지정할 수도 있음: `CREATE INDEX i ON users (name COLLATE NOCASE)`는 `name = 'kim' COLLATE NOCASE`와 `ORDER BY name COLLATE NOCASE`에 쓰임

## CTE, 식 인덱스, 생성 컬럼, 테이블 값 함수

```sql
-- CTE: 이름 붙인 서브쿼리. 뒤의 CTE는 앞의 것을 볼 수 있고, 여러 번 참조해도 한 번만 계산
WITH totals (uid, total) AS (SELECT user_id, SUM(amount) FROM orders GROUP BY user_id),
     top AS (SELECT MAX(total) AS m FROM totals)
SELECT u.name FROM users u JOIN totals t ON t.uid = u.id, top WHERE t.total = top.m;

-- 재귀 CTE: 조직도에서 CTO 아래 전원 (세대 순)
WITH RECURSIVE under (id, name, depth) AS (
  SELECT id, name, 0 FROM emp WHERE name = 'cto'
  UNION ALL
  SELECT e.id, e.name, u.depth + 1 FROM emp e JOIN under u ON e.boss = u.id
)
SELECT name, depth FROM under;

-- 식 인덱스: 조건을 인덱스의 식과 같게 쓰면 사용됨 (EXPLAIN으로 확인)
CREATE UNIQUE INDEX users_email ON users (lower(email));
SELECT id FROM users WHERE lower(email) = 'kim@example.com';
CREATE INDEX docs_city ON docs (json_extract(body, '$.city'));

-- 생성 컬럼: 행을 쓸 때 계산해 저장. 일반 컬럼처럼 인덱스·제약을 걸 수 있음
CREATE TABLE items (id INTEGER PRIMARY KEY, price DECIMAL(10,2), qty INT,
  total DECIMAL(12,2) GENERATED ALWAYS AS (price * qty) STORED);

-- 테이블 값 함수: JSON 배열을 행으로 펼쳐 조인
SELECT p.id, j.value AS tag FROM posts p, json_each(p.tags) j WHERE j.value = 'go';
SELECT value FROM generate_series(1, 10, 2);

-- 소계와 총계: GROUPING(x)는 x가 합쳐진 행에서 1
SELECT region, product, sum(amount) FROM sales GROUP BY ROLLUP (region, product);

-- 고객마다 최근 주문 3개: LATERAL은 왼쪽 테이블의 컬럼을 볼 수 있음
SELECT c.name, o.* FROM customers c
LEFT JOIN LATERAL (SELECT id, total FROM orders WHERE customer_id = c.id ORDER BY id DESC LIMIT 3) o ON true;
```

- **CTE**: 같은 `WITH`의 이름은 뒤에 있는 것도 쓸 수 있습니다. 재귀하는 본문은 `초기 SELECT UNION [ALL] 재귀 SELECT` 형태이고, 재귀 SELECT는 자기 이름을 `FROM`에서 한 번만(서브쿼리 안은 불가) 참조합니다. `UNION`은 이미 나온 행을 버리므로 순환 그래프에서도 끝납니다. 본문의 `LIMIT`은 결과 행 수를 제한하고(끝없는 재귀를 멈춤), `ORDER BY`는 SQLite처럼 다음에 처리할 행의 순서를 정합니다(`ORDER BY depth DESC`면 깊이 우선). `RECURSIVE` 없이 자기 이름을 쓰면, 같은 이름의 테이블이나 뷰가 있을 때는 그것을 가리킵니다. 서로를 참조하는 CTE들은 함께 계산하며, 재귀 SELECT는 그중 하나만 한 번 참조할 수 있고 본문에 `ORDER BY`·`LIMIT`을 쓸 수 없습니다. 끝나지 않는 재귀는 쿼리 타임아웃으로 중단하세요.
- **`ANY`/`ALL`**: `x > ALL (SELECT …)`, `x = ANY (SELECT …)`(`SOME`도 같음). `NULL`은 표준 SQL대로 처리합니다. 배열이나 값 목록은 받지 않습니다.
- **소계**: `ROLLUP`, `CUBE`, `GROUPING SETS`는 일반 식과 섞거나(`GROUP BY year, ROLLUP (region, product)`) 여러 개를 쓸 수 있고, 묶음은 최대 4,096개입니다. 묶이지 않은 식은 그 행에서 `NULL`이며, `GROUPING(a, b)`로 데이터의 `NULL`과 구별합니다.
- **`LATERAL`**: `RIGHT`·`FULL JOIN`의 왼쪽에는 쓸 수 없습니다. 왼쪽 행마다 다시 계산하므로 안쪽 조건에 인덱스가 있는 것이 좋습니다.
- **식 인덱스**: 식에는 그 테이블의 컬럼과 결정적 함수만 쓸 수 있습니다(서브쿼리·집계·파라미터·`'now'` 불가). 결과 타입을 아는 식(`lower(x)`·`a || b`는 TEXT, `length(x)`는 INTEGER, `CAST(x AS t)`는 t)은 컬럼과 똑같이 동등·`IN`·범위 조건과 `ORDER BY`에 쓰이고, 그 밖의 식(`a + b`, `json_extract(…)`, `doc ->> 'k'`)은 **동등·`IN` 조건에만** 쓰입니다 — 범위 검색이 필요하면 `CAST(json_extract(doc, '$.age') AS INTEGER)`처럼 타입을 정하세요. 복합 인덱스에 컬럼과 섞어 쓸 수 있고(`(lower(name), age)`), `UNIQUE`와 부분 인덱스(`WHERE`)도 됩니다. `UNIQUE` 식은 `ON CONFLICT (lower(email)) DO UPDATE …`의 대상이 됩니다. 식을 계산할 수 없는 행(예: 문자열에 대한 산술)은 저장이 거부됩니다.
- **생성 컬럼**: `[GENERATED ALWAYS] AS (식) [STORED | VIRTUAL]`. 두 종류 모두 행을 쓸 때 계산해 저장합니다(`VIRTUAL`도 저장됨). 식은 같은 행의 컬럼을 참조하며, 다른 생성 컬럼도 순환만 없으면 됩니다. 값을 직접 넣거나 바꿀 수 없고, 컬럼 목록 없는 `INSERT INTO t VALUES (…)`에는 일반 컬럼 값만 줍니다. `ALTER TABLE ADD COLUMN`으로 추가하면 있는 행의 값도 계산합니다.
- **`json_each(json [, path])`**는 배열·객체의 바로 아래 항목마다, **`json_tree`**는 그 아래 전체에 대해 한 행을 냅니다. 컬럼은 SQLite와 같습니다: `key`, `value`, `type`, `atom`, `id`, `parent`, `fullkey`, `path`. **`generate_series(start, stop [, step])`**의 컬럼은 `value`. 인수에는 왼쪽에 있는 테이블의 컬럼과 서브쿼리를 쓸 수 있고, `LEFT JOIN json_each(…) j ON 1`로 항목이 없는 행도 남길 수 있습니다.

## 온톨로지·그래프

```sql
-- 계층: 조상·자손 관계를 자동 유지 (다중 상속 가능, 순환은 거부)
CREATE TABLE subclass (child TEXT NOT NULL, parent TEXT, UNIQUE (child, parent));
CREATE CLOSURE class_tree ON subclass (child, parent);
SELECT des FROM class_tree WHERE anc = 'ex:Fastener';       -- 하위 개념 전부 (인덱스 조회)

-- 일반 관계: 닿는 노드와 최단 경로
SELECT node, depth FROM graph_walk('part_of', 'part', 'whole', 'bolt', 3);
SELECT node FROM graph_path('part_of', 'part', 'whole', 'bolt', 'plant') ORDER BY step;
```

- `CREATE CLOSURE 이름 ON 원본 (자식열, 부모열)`이 만드는 `이름(anc, des, depth)`는 읽기 전용이며, 원본이 바뀐 문장이 끝날 때 바뀐 노드와 그 아래만 다시 계산합니다. 덤프·VACUUM·복제·무결성 검사에 포함됩니다.
- `graph_walk(간선, 출발열, 도착열, 시작 [, 최대깊이 [, 'out'|'in'|'both']])`, `graph_path(…, 시작, 목표 …)`. 조건이 있는 관계(트리플의 술어 하나)는 뷰로 만들어 그 이름을 줍니다.
- 뷰·`WITH`·파생 테이블에 대한 `열 = 상수`·`열 IN (…)` 조건은 안쪽 계산에 먼저 반영됩니다(`EXPLAIN`에 `pushed`). 재귀 CTE는 반복 단계가 그대로 넘기는 열에만 적용됩니다.
- 자세한 사용법·측정·제약: [docs/ONTOLOGY.md](docs/ONTOLOGY.md)

## 스키마 예

```sql
CREATE TABLE dept (id INTEGER PRIMARY KEY, code TEXT UNIQUE COLLATE NOCASE, name TEXT);
CREATE TABLE emp (
  id      INTEGER PRIMARY KEY,
  dept_id INT REFERENCES dept ON DELETE CASCADE,
  email   TEXT NOT NULL,
  salary  INT CHECK (salary >= 0),
  UNIQUE (dept_id, email)
);
CREATE INDEX emp_dept ON emp (dept_id);        -- FK 컬럼에는 인덱스를 권장
CREATE VIEW payroll AS SELECT d.name, sum(e.salary) AS total FROM emp e JOIN dept d ON d.id = e.dept_id GROUP BY d.name;

INSERT INTO emp (dept_id, email, salary) VALUES (1, 'kim@example.com', 100)
  ON CONFLICT (dept_id, email) DO UPDATE SET salary = excluded.salary
  RETURNING id;
```

## 동시성과 내구성

- **스냅샷 읽기**: 각 조회는 시작 시점의 커밋 상태를 읽습니다. 오래 걸리는 조회가 있어도 커밋은 기다리지 않고, 조회는 그 사이의 커밋을 보지 않습니다.
- 쓰기 트랜잭션은 한 번에 하나입니다. 다른 쓰기는 `BusyTimeout`(기본 5초)까지 기다린 뒤 `ErrBusy`를 반환합니다.
- **커밋**: 변경 페이지를 WAL에 추가하고 fsync 1회 후 공개합니다. WAL이 1,000페이지를 넘으면 열린 스냅샷이 허용하는 범위까지 DB 파일로 옮기는 체크포인트가 자동 실행됩니다.
- **크래시 복구**: 다음 `Open` 시 WAL의 완전한 커밋만 재적용하고 잘린 커밋은 버립니다. `kill -9` 반복 테스트로 "응답한 커밋은 모두 남고, 진행 중이던 커밋은 전부 반영되거나 전혀 반영되지 않음"을 검증합니다.
- **그룹 커밋**: 동시에 커밋하는 트랜잭션들의 WAL fsync를 한 번으로 묶습니다 (32 고루틴 동시 자동 커밋 ~1만 건/초).
- **손상 감지**: 모든 페이지에 CRC32가 있어 디스크에서 읽을 때 검증합니다. `db.IntegrityCheck()`(CLI `.check`)는 트리 구조, 페이지 누수/중복 사용, 인덱스와 테이블 일치, 외래 키를 검사합니다.
- **공간 회수**: 삭제로 빈 페이지는 같은 파일 안에서 재사용됩니다. `VACUUM`(또는 `db.Vacuum(ctx)`)은 파일을 새로 압축해 교체합니다 — 읽기는 계속되고 쓰기는 끝날 때까지 기다리며, 복제본은 스냅샷으로 다시 동기화됩니다. `VACUUM INTO '파일'`(또는 `db.VacuumInto(ctx, 경로)`)은 압축한 사본을 새 파일로 만듭니다(서버의 클라이언트는 쓸 수 없음).
- **TEMP 테이블**: `CREATE TEMP TABLE/VIEW/TRIGGER`로 만든 것은 그 연결(`Conn`, 서버·드라이버의 연결 하나)에만 보이고 연결을 닫으면 없어집니다. 메모리에만 두며 파일·덤프·백업·복제본에 남지 않습니다. 트랜잭션과 세이브포인트는 함께 적용됩니다. `db.Exec`처럼 DB에서 바로 실행하는 문장은 모두 한 연결로 봅니다. HTTP API는 요청마다 새 연결입니다. 이름이 같으면 TEMP가 먼저이고 `main.t`·`temp.t`로 구별합니다. 모두 메모리에 있으므로 큰 데이터에는 일반 테이블을 쓰세요.
- **메모리 상한**: `Options.CacheSize`(기본 32 MiB, 페이지·노드 캐시), `Options.SortMemory`(기본 64 MiB, 초과 시 `Options.TempDir`에 임시 파일), `Options.TxMemory`(기본 64 MiB: 쓰기 트랜잭션이 바꾼 페이지가 이를 넘으면 임시 파일로 옮김 — 메모리보다 큰 트랜잭션 가능, 암호화 DB는 임시 파일도 암호화).
- **취소·타임아웃**: `ExecContext/QueryContext`의 context나 `Options.QueryTimeout`으로 실행 중인 문장을 중단하고 롤백합니다.
- 한 파일은 한 프로세스만 열 수 있습니다 (Unix `flock`).

## 성능 (참고치)

4코어 리눅스 컨테이너, `go test -bench .` 기준:

| 작업 | 시간 |
|------|------|
| 트랜잭션 내 INSERT (인덱스 1개 포함) | ~18 µs/행 |
| 자동 커밋 INSERT, 32 고루틴 동시 (그룹 커밋) | ~1만 건/초 |
| PK 조회 (10만 행, `QueryRow`) | ~2.7 µs |
| 보조 인덱스 조회 (10만 행) | ~3.6 µs |
| 인덱스 범위 100행 | ~70 µs |
| 10만 행 전체 스캔 + GROUP BY | ~27 ms |
| 인덱스 없는 조인 1,500 × 200,000 (해시 조인) | ~0.25 s |
| 20만 행 `SELECT *` 스트리밍 | 힙 증가 ~6 MB |

대량 삽입은 반드시 트랜잭션으로 묶으세요.

## 현재 제약 사항

> 보완 항목과 개발 계획은 [docs/ROADMAP.md](docs/ROADMAP.md)를 보세요.

**없는 기능** (쓰면 오류가 납니다)

- `ATTACH`, `INTERVAL`, `information_schema`(대신 `sqlite_schema`·`pragma_*`)
- 파일 포맷 버전 1, 2(개발 중 버전)로 만든 파일은 열 수 없음(현재 포맷은 3, 암호화 파일은 4)

**SQLite와 다른 점**

- 컬럼 타입을 지킴(SQLite의 `STRICT`에 가까움): 손실 없이 바꿀 수 없는 값은 저장이 거부됨. 숫자가 아닌 문자열의 산술(`'a' + 1`)도 0으로 보지 않고 오류
- 외래 키는 항상 적용되고 끌 수 없음. 부모 테이블이 먼저 있어야 하며, 참조되는 부모 테이블은 `DROP`할 수 없음. 즉시 검사는 문장이 끝날 때, 지연 제약은 `COMMIT` 때. 지연 검사에 실패한 SQL의 `COMMIT`은 SQLite처럼 트랜잭션을 열어 두지만, Go API의 `Tx.Commit()`은 롤백함
- 기본 키 컬럼은 복합 키라도 항상 `NOT NULL`(SQLite는 `INTEGER PRIMARY KEY`가 아니면 NULL을 허용)
- `UPDATE`·`DELETE`는 행 번호 순서로 바꿈(SQLite는 고른 인덱스의 순서). 고유 키를 옮기는 `UPDATE`(`SET n = n + 1`)의 성공 여부가 인덱스 선택에 따라 달라지지 않음
- `INSERT OR FAIL`이 중간에 실패하면 실패한 행은 번호를 쓰지 않지만, 앞서 들어간 행의 `AUTOINCREMENT` 번호는 기록함(SQLite는 그 번호를 다시 쓸 수 있음)
- 별칭 없이 `FROM main.t, temp.t`처럼 이름이 같은 테이블을 함께 쓸 수 없음(별칭을 붙이면 됨). 복제본에서는 TEMP 테이블을 만들 수 없음
- 큰따옴표는 항상 이름(SQLite는 그런 컬럼이 없으면 `"abc"`를 문자열로 읽어 오타를 놓침). 괄호 조인의 `USING` 컬럼이 다시 겹치는 `SELECT *`는 SQLite에서는 모호하다는 오류이고 여기서는 결과를 냄
- `main` 테이블에 만든 TEMP 트리거는 나중에 같은 이름의 TEMP 테이블이 생겨도 원래 테이블에 남음(SQLite는 이름 변경 뒤 TEMP 테이블에 다시 연결함)
- `LIKE`, `lower`/`upper`, `NOCASE`는 영어가 아닌 글자의 대소문자도 구별 없이 다룸(`'É' LIKE 'é'`는 참, SQLite는 ASCII만)
- `%`는 실수도 나머지를 계산(`7.9 % 3`은 1.9, SQLite는 1.0). `strftime`의 모르는 형식은 `NULL`이 아니라 오류. `round(1234.5, -2)`는 1200(SQLite는 음수 자릿수를 0으로 봄)
- `ALTER TABLE … RENAME`은 뷰와 트리거의 이름도 바꿈. 무엇을 가리키는지 확실하지 않으면(다른 테이블에도 같은 컬럼이 있는 경우 등) 아무것도 바꾸지 않고 오류를 냄
- 이름이 `bangdb_`, `sqlite_`, `pragma_`로 시작하는 테이블·뷰는 만들 수 없음

**실행 방식의 한계**

- CTE·뷰는 참조될 때 계산해 메모리에 둠. 바깥 질의의 `열 = 상수`/`열 IN (상수…)` 조건만 안으로 들어가고(재귀 CTE는 그대로 넘겨지는 열만), 다른 테이블 값에 따른 조건은 전체를 계산
- 타입을 알 수 없는 식의 인덱스는 동등·`IN` 조건에만 쓰임. 식 인덱스는 covering index로 쓰이지 않음
- 생성 컬럼은 항상 저장됨(`VIRTUAL` 포함)
- 테이블 값 함수가 있는 조인은 쓴 순서대로 실행(재배치 없음)
- 윈도우 함수가 있는 조회는 결과 행을 메모리에 모은 뒤 계산. 집합 연산(`UNION` 등)과 해시 조인의 빌드 측도 메모리에서 처리
- 조인 순서는 비용 추정(테이블 크기, `ANALYZE` 통계)으로 정하되 `LEFT`/`RIGHT`/`FULL JOIN`과 `ORDER BY … LIMIT` 질의는 쓴 순서를 따름 → `EXPLAIN`으로 확인. 통계는 평균값이라 값 분포가 치우친 컬럼은 잘못 추정할 수 있음
- 열린 `Rows`·긴 조회는 그 시점 이후의 체크포인트(와 `VACUUM` 교체)를 막아 WAL이 커질 수 있음 → 다 읽은 `Rows`는 닫기

## 문서

- [호환성 정책](docs/COMPATIBILITY.md) · [변경 이력](CHANGELOG.md)

- [보완 검토와 개발 계획 (ROADMAP)](docs/ROADMAP.md)
- [아키텍처](docs/ARCHITECTURE.md)
- [온톨로지·지식 그래프로 쓰기](docs/ONTOLOGY.md)
- [백업과 미러링](docs/REPLICATION.md)
- [안드로이드 앱에 내장하기](docs/ANDROID.md)
- [시계열·인메모리 DB 확장 적합성 검토](docs/REVIEW-timeseries-inmemory.md)

## 빌드와 버전

```bash
scripts/build.sh            # 이 PC용 → dist/bangdb-<버전>-<os>-<arch>
scripts/build.sh all        # Windows·macOS·Linux 전부
scripts/build.sh install    # 버전을 넣어 go install
bangdb -version             # 예: bangdb 0.6.44 (1a2b3c4, 2026-10-26T23:30:00Z)
```

버전은 `VERSION` 파일의 기준 버전(주.부)에 **커밋 수**를 붙인 `주.부.커밋수`이므로, 커밋이 생길 때마다 빌드 버전이 올라갑니다. 커밋하지 않은 변경이 있으면 `-dirty`가 붙습니다. 기능 단계가 바뀌면 `VERSION`(예: 0.6 → 0.7)을 올리세요. 셸에서는 `.version`, 코드에서는 `bangdb.Version`/`bangdb.VersionString()`.

## 개발

```bash
go test ./...           # 단위/통합 테스트
go test -race ./...     # 레이스 검사
BANGDB_TEST_STORE=reversed go test .   # 저장 방식 인터페이스 우회 검사
BANGDB_TEST_STORE=memory go test .     # 모든 테이블을 인메모리로 실행
go test -run TestSQLDiff .             # testdata/sqldiff의 기대값(SQLite가 계산)과 비교
go test -bench . -run XXX .
```

`testdata/sqldiff/*.txt`는 SQL 문장과 그 결과를 적은 파일이고, 결과는 SQLite가 채웁니다. 질의를 추가한 뒤 `python3 scripts/sqldiff.py testdata/sqldiff/파일.txt`를 실행하면 기대값이 기록되고, 테스트가 BangDB의 결과를 그것과 비교합니다.

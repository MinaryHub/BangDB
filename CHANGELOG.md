# 변경 이력

버전은 `주.부.커밋수`입니다(`VERSION` + 커밋 수, `bangdb -version`). 호환성 약속은 [docs/COMPATIBILITY.md](docs/COMPATIBILITY.md).

## 0.8 — SQL 완성도, 셸, 온톨로지 (2026-12-25)

### SQL 완성도 2단계: SQLite와 대조해 검증한 SQL

새 기능

- **조인**: `RIGHT`/`FULL [OUTER] JOIN`, `NATURAL`, `USING (…)`, 괄호 조인
- **집계**: `FILTER (WHERE …)`, 인수 뒤 `ORDER BY`(`group_concat(x, ',' ORDER BY y)`), `string_agg`, `median`, `percentile*`, `stddev*`, `var*`, `bit_and/or/xor`, `bool_and/or`, `every`
- **윈도우**: 이름 있는 윈도(`WINDOW w AS (…)`), 숫자 오프셋 `RANGE`, `GROUPS`, `EXCLUDE`
- **소계**: `GROUP BY ROLLUP`/`CUBE`/`GROUPING SETS`, `WITH ROLLUP`/`WITH CUBE`, `GROUPING()`
- **서브쿼리**: `x > ANY (SELECT …)`·`ALL`·`SOME`, `LATERAL (SELECT …)`, 테이블 값 함수의 인수에 서브쿼리(`json_each((SELECT …))`), 바깥 질의의 컬럼만 쓰는 집계를 바깥 질의에서 계산
- **CTE**: 서로를 참조하는 상호 재귀, 같은 `WITH`의 뒤에 있는 이름 참조, `RECURSIVE`를 쓰지 않은 재귀(SQLite와 같음)
- **함수** 약 60개: 수학, 문자열(`concat`, `lpad`, `split_part`, `format` …), 정규식, 해시, UUID, JSON(`json_pretty`, `json_array_insert`, `json_error_position`), `timediff`. 날짜 수식어는 SQLite 전체(`'+HH:MM'`, `'ceiling'`, `'subsec'`, `'auto'` 등)
- **문장**: `SAVEPOINT`/`RELEASE`/`ROLLBACK TO`, `VALUES`, `CREATE TABLE … AS SELECT`, `UPDATE … FROM`, `UPDATE (a, b) = (…)`, `UPDATE`/`DELETE … ORDER BY … LIMIT`, `UPDATE OR IGNORE/REPLACE`, `INSERT … DEFAULT VALUES`, 여러 `ON CONFLICT` 절과 식 대상(`ON CONFLICT (lower(email))`), `CREATE OR REPLACE VIEW`, `REINDEX`
- **충돌 처리**: `INSERT`/`UPDATE OR FAIL`·`OR ROLLBACK`·`OR ABORT`, 제약에 붙이는 `ON CONFLICT`(`UNIQUE ON CONFLICT REPLACE`, `NOT NULL ON CONFLICT IGNORE`, 기본 키 포함), `RAISE(FAIL)`·`RAISE(ROLLBACK)`. 우선순위와 여러 제약을 함께 어길 때의 순서도 SQLite와 같음
- **TEMP**: `CREATE TEMP TABLE/VIEW/TRIGGER`와 `main.`·`temp.` 이름. 연결마다 따로 있고 메모리에만 두며, 트랜잭션·세이브포인트에 함께 들어감. `sqlite_temp_schema`, `PRAGMA temp.…`
- **JSONB**: `jsonb()`, `jsonb_extract/array/object/set/insert/replace/remove/patch/array_insert`, `jsonb_group_array/object`, `jsonb_each/tree`. SQLite의 바이너리 형식 그대로라 파일을 주고받을 수 있고, 모든 JSON 함수가 JSONB도 받음. `json_valid(x, 플래그)`
- **JSON5**: 모든 JSON 함수가 JSON5 텍스트를 받음(따옴표 없는 이름, 작은따옴표, 끝 쉼표, 주석, `0x1F`·`.5`·`Infinity` 등). 결과는 일반 JSON으로 씀. `json_valid(x)`는 그대로 엄격하고 `json_valid(x, 2)`가 JSON5를 인정. JSON 텍스트의 중첩은 JSONB·SQLite처럼 1,000단계까지
- **`VACUUM INTO '파일'`**, `DB.VacuumInto`. `PRAGMA application_id`, `unistr`, `unistr_quote`, `sqlite_compileoption_used/get`
- **스키마**: 지연 외래 키(`DEFERRABLE INITIALLY DEFERRED`, `PRAGMA defer_foreign_keys`), `ON DELETE/UPDATE SET DEFAULT`, `INSTEAD OF` 트리거, 인덱스 컬럼별 `COLLATE`, 다른 생성 컬럼을 참조하는 생성 컬럼, `ALTER TABLE ADD COLUMN`에 `CHECK`/`REFERENCES`/생성 컬럼, `ALTER COLUMN … SET/DROP DEFAULT`, `SET/DROP NOT NULL`
- 테이블·컬럼 이름을 바꾸면 **뷰와 트리거의 SQL도 함께 바뀜**. 확실하지 않으면 오류를 내고 아무것도 바꾸지 않음. 뷰나 트리거가 쓰는 컬럼의 `DROP COLUMN`도 거부
- 시스템 테이블 `sqlite_schema`(`sqlite_master`), `sqlite_sequence`, `pragma_*` 테이블 값 함수
- **Go 사용자 함수**: `DB.CreateFunction`, `DB.CreateAggregate`(윈도우 함수로도 동작)

바뀐 동작 (업그레이드할 때 확인하세요)

- 비교와 정렬이 SQLite의 타입 친화도·collation 규칙을 따름. 예: TEXT 컬럼과 숫자의 비교, `COLLATE`가 없을 때 쓰는 규칙의 우선순위
- `GROUP BY 1`은 첫 번째 결과 컬럼으로 묶음(지금까지는 상수 1로 묶어 한 행을 냄)
- 스칼라 함수의 세부 규칙이 SQLite와 같아짐: `substr`의 0·음수 위치와 음수 길이, `CAST('12abc' AS INT)`(0이 아니라 12), `CAST(3.0 AS NUMERIC)`(정수 3), 날짜 함수에 준 숫자(율리우스일로 읽음. 유닉스 초는 `datetime(n, 'unixepoch')`), 빈 서브쿼리에 대한 `NULL IN (…)`(`NULL`이 아니라 0)
- REAL을 문자열로 바꾸면 `1`이 아니라 `1.0`(`CAST(x AS TEXT)`, `||`, 문자열 함수). `Scan`과 셸의 표시는 그대로
- 서브쿼리 안의 집계가 바깥 질의의 컬럼만 쓰면 바깥 질의의 집계임. `SELECT (SELECT max(o.x) FROM t) FROM o`는 `o`의 행마다가 아니라 한 행을 냄
- `WITH a AS (SELECT … FROM b), b AS (…)`에서 `b`는 같은 이름의 테이블이 있어도 뒤의 CTE를 가리킴
- `ORDER BY` 없는 `id IN (3, 1, 2)`는 쓴 순서가 아니라 행 번호 순서로 결과를 냄
- 실행 중에 실패한 문장 뒤의 `changes()`는 오류의 종류와 상관없이 0
- 외래 키는 행마다가 아니라 **문장이 끝날 때** 검사. `CASCADE` 등으로 바뀐 행도 트리거를 실행
- **트리거는 기본적으로 자기 자신을 다시 부르지 않음**(SQLite의 기본값). `AFTER UPDATE … BEGIN UPDATE 같은 테이블 …`(수정 시각 기록 등)이 "too many levels" 오류 없이 동작함. 트리거의 재귀에 기대던 스키마는 연결마다 `PRAGMA recursive_triggers = on`을 실행해야 함
- `BEFORE` 트리거는 `NOT NULL`·`CHECK` 검사보다 먼저 실행되고, 저장될 타입으로 바뀐 값을 봄. `INSERT OR IGNORE`처럼 문장에 쓴 충돌 처리는 그 문장이 부른 트리거 안의 문장에도 적용
- 자동으로 정하는 행 번호가 SQLite와 같아짐: 가장 큰 번호의 행을 지우면 그 번호를 다시 씀(`AUTOINCREMENT`는 다시 쓰지 않음). `UPDATE`·`DELETE`는 어떤 인덱스로 찾았든 행 번호 순서로 바꿈
- `PRAGMA defer_foreign_keys = on`이면 `RESTRICT`도 `COMMIT`까지 미룸
- **트랜잭션을 끝내는 오류가 생김**: `RAISE(ROLLBACK)`, `OR ROLLBACK`, `ON CONFLICT ROLLBACK`에서 실패하면 문장뿐 아니라 트랜잭션 전체가 취소됨. `RAISE(ROLLBACK)`과 `RAISE(FAIL)`은 지금까지 `ABORT`로 처리했음. `RAISE`의 오류는 이제 `ErrConstraint`에 해당함
- `CREATE TEMP TRIGGER`는 지금까지 `TEMP`를 무시하고 파일에 저장했으나, 이제 그 연결의 트리거임. 이전 파일에 저장된 것은 그대로 동작함
- JSON 객체의 중복된 이름을 하나로 합치지 않고 모두 유지(조회는 첫 번째). `json_group_object`는 이름이 `NULL`인 행을 건너뜀
- `DROP TABLE IF EXISTS 뷰`와 `DROP VIEW IF EXISTS 테이블`은 조용히 넘어가지 않고 오류를 냄
- HTTP API의 `/query`·`/exec`·`/batch`도 요청마다 따로 연결을 씀. 다른 요청의 `last_insert_rowid()`나 `PRAGMA recursive_triggers`에 영향을 받지 않음
- 이름이 `bangdb_`·`sqlite_`·`pragma_`로 시작하는 테이블·뷰를 새로 만들 수 없음
- 이전 버전에서 만든 식 인덱스 중 규칙이 바뀐 것은 첫 쓰기 때 자동으로 다시 만들어짐. 그때까지 조회는 그 인덱스를 쓰지 않으므로 결과는 항상 맞음
- 카탈로그 필드 추가(`Index.colls`, `Index.sem`, `Index.seq`, `ForeignKey.deferred`, 제약의 `ON CONFLICT`를 담는 `or` 필드, `onDelete`/`onUpdate`의 `SET DEFAULT`): 이 기능을 쓴 파일은 이전 버전에서 열 수 없음

고친 결함

- **적용되지 않던 `UNIQUE`**: `a INT UNIQUE … PRIMARY KEY (a, b)`처럼 복합 기본 키의 첫 컬럼에 붙은 `UNIQUE`(기본 키가 아닌 컬럼도 인덱스 이름이 겹치면 해당. 예: `UNIQUE (a, b)`와 컬럼 `a_b`)가 오류 없이 무시되었음. 이전 버전에서 만든 테이블은 `PRAGMA integrity_check`가 알려 주고, `REINDEX 테이블`이 제약을 살림(중복된 값이 있으면 먼저 정리해야 함)
- **부모 없는 외래 키**: `SET DEFAULT`의 기본값이 지금 지우거나 바꾸는 키와 같으면 부모가 없는 참조가 남았음. 이제 문장이 실패함. 이전 데이터는 `PRAGMA foreign_key_check`로 확인
- `WHERE x IS NOT NULL` 부분 인덱스가 있고 `x NOT IN (SELECT …)`의 서브쿼리가 비었을 때, `x`가 `NULL`인 행이 결과에서 빠지던 문제
- `a JOIN (b FULL JOIN c USING (k)) USING (k)`처럼 괄호 안팎에서 같은 컬럼으로 `USING`을 쓰고 안쪽이 `RIGHT`·`FULL JOIN`이면 조인 조건이 사라지던 문제(이 단계에서 추가한 기능의 결함)
- `ROLLBACK TO`나 실패한 `ALTER TABLE … RENAME` 뒤에 지연 외래 키 검사가 빠질 수 있던 문제
- 테이블이 지워진 뷰가 있는 덤프를 가져올 수 없던 문제(그 뷰는 건너뛰고 `Skipped`에 표시), `UPDATE OF`나 `NEW`/`OLD`로 트리거가 쓰는 컬럼을 지울 수 있던 문제

성능 (5만 행 테이블, 이 단계 이전과 비교)

- 질의가 쓰는 컬럼만 저장된 행에서 읽음: 전체 스캔과 필터 1.2~2.5배, `UPDATE`·UPSERT 약 2배 빠름
- `x IN (SELECT …)`이 값마다 인덱스나 행 번호를 찾음(지금까지는 전체 스캔). 서브쿼리가 있는 조건도 필요한 테이블을 읽은 직후에 평가함(지금까지는 조인이 끝난 뒤)
- JSON 텍스트를 1.6배 빠르게 읽음
- 정렬을 병합 정렬로 바꾸고(`ORDER BY` 1.5배), 윈도우 함수는 파티션을 해시로 나눔(2배), 해시 조인 테이블의 할당을 줄임(1.6배). `strftime` 등 날짜 함수 3.5배

검증

- `testdata/sqldiff`: 기대값을 SQLite가 계산한 SQL 파일(`TestSQLDiff`, `scripts/sqldiff.py`). 무작위로 만든 질의 2만여 개를 SQLite와 비교하며 찾은 차이를 고침
- 트랜잭션·세이브포인트·외래 키·트리거·스키마 변경을 섞은 무작위 시나리오 1만여 개(문장 100만여 개, TEMP 객체와 충돌 처리 포함)를 SQLite와 한 문장씩 비교하며 찾은 차이를 고침. 남은 차이는 README의 "SQLite와 다른 점"에 정리. 그중 일부는 `testdata/sqldiff/scenario.txt`에 남김

### 온톨로지, CTE, 셸

- **폐포 테이블** `CREATE CLOSURE 이름 ON 원본 (자식열, 부모열)` / `DROP CLOSURE`: 계층(트리 또는 다중 부모 DAG)의 모든 (조상, 자손, 최단 거리)를 자동 유지하는 읽기 전용 테이블. 원본 변경은 문장 끝에 바뀐 노드와 그 아래만 재계산(바뀐 행만 고침), 순환을 만드는 간선은 문장 실패. 이름 변경 추적, 덤프(`CREATE CLOSURE`로 출력)·VACUUM·재오픈·복제 지원, `IntegrityCheck`가 독립 재계산과 비교, `PRAGMA schema`에 표시, `Tx.ForceClosureWrite`(복구용). 카탈로그 항목 `h` 추가: 이 기능을 쓴 파일은 이전 버전에서 열 수 없음
- **그래프 탐색 함수** `graph_walk(간선, 출발열, 도착열, 시작 [, 최대깊이 [, 방향]])`(node, depth, parent)와 `graph_path(…, 시작, 목표 …)`(step, node): 너비 우선·순환 안전, 테이블(인덱스 조회) 또는 뷰(문장마다 한 번 계산)를 간선으로 사용. 테이블 값 함수가 DB를 읽을 수 있게 됨
- **뷰·CTE·파생 테이블 조건 push-down**: 바깥의 `열 = 상수`·`열 IN (상수…)`를 본문 각 SELECT의 WHERE(그룹이면 HAVING)로, 재귀 CTE는 그대로 넘겨지는 열에 한해 시작 SELECT로. `EXPLAIN`에 `(pushed …)` 표시. 10만 개 계층의 폐포 뷰 조회 2.6 s → 17 ms
- 온톨로지 사용 안내 [docs/ONTOLOGY.md](docs/ONTOLOGY.md)

- **CTE**: `WITH name [(cols)] AS (…)`와 **`WITH RECURSIVE`** — `SELECT`/`INSERT`/`UPDATE`/`DELETE` 앞, 서브쿼리·파생 테이블·뷰 안. 재귀는 SQLite 방식(큐에서 행을 꺼내 재귀 SELECT에 넣음): `UNION`은 중복 제거, 본문의 `LIMIT`/`OFFSET`은 결과 제한, `ORDER BY`는 처리 순서(깊이 우선·너비 우선)
- **식 인덱스**: `CREATE [UNIQUE] INDEX … ON t (lower(email), …) [WHERE …]`. 조건·`ORDER BY`가 인덱스의 식과 같으면 플래너가 사용. 타입을 아는 식은 범위·정렬에도, 그 밖의 식은 동등·`IN`에 사용. `PRAGMA index_info`는 식 부분을 SQLite처럼 `cid = -2`로 표시
- **생성 컬럼**: `c TYPE [GENERATED ALWAYS] AS (식) [STORED|VIRTUAL]` (쓸 때 계산해 저장). 덤프는 생성 컬럼 값을 빼고 내보냄
- **테이블 값 함수**: `json_each`, `json_tree`(SQLite와 같은 컬럼), `generate_series` — 왼쪽 테이블의 컬럼을 인수로 받는 lateral 조인
- `PRAGMA schema [(이름)]`: 테이블·인덱스·뷰·트리거의 CREATE 문 (`type`, `name`, `tbl_name`, `sql`)
- **CLI 셸**: 줄 편집(방향키, Home/End, Ctrl-A/E/K/U/W), 히스토리(↑/↓, `~/.bangdb_history`, `-history`), Tab 자동 완성(테이블·컬럼·키워드·점 명령) — 외부 의존성 없이 Linux·macOS·FreeBSD·Windows 콘솔 지원. `.mode table|list|csv|json|line`, `.headers on|off`, `.output FILE`. 명령줄 인수로 점 명령 실행(`bangdb app.db ".mode csv" "SELECT …"`). 원격 셸에서 `.tables`·`.schema` 사용 가능. 표 출력이 전각 문자(한글 등) 폭을 맞춤
- 카탈로그에 필드 추가(`Index.exprs`, `Column.generated`): 이 기능을 쓴 파일은 이전 버전에서 열 수 없음(되돌리기는 원래 미지원). 기능을 쓰지 않은 파일의 형식은 그대로

## 0.7 — 실 프로젝트 적용 보완 (2026-11-03)

- **BangDB Manager 연결**: HTTP API에 `/v1/*`(health·tables·query·stats) 추가 — Manager의 "BangDB (Go)" 연결 종류가 그대로 동작. Basic 인증은 아무 사용자 + `-password` 값도 허용, `/v1/stats`에 API 요청·인증 거부 수
- CLI: Termux(안드로이드)에서 모든 명령이 "database file is corrupt"로 실패하던 문제 수정(링커가 넘기는 실행 파일 경로를 DB로 오인). 열기 오류에 파일 경로 표시, DB가 아닌 파일을 열 때 `-wal`을 만들지 않음
- **안드로이드 앱 내장**: `mobile/` 래퍼(gomobile) → `.aar`, Kotlin/Java `com.knoxxr.bangdb` (`Database`, `Tx`, `Rows`, `Args`, `Migrations`). CI가 `.aar`를 만들고 예제를 컴파일. `scripts/build.sh aar`, `all`에 android/arm64 CLI 추가 (docs/ANDROID.md)
- Windows 파일 잠금(`LockFileEx`): 두 프로세스가 같은 파일을 여는 것을 막음. 모든 OS에서 두 번째 열기는 `ErrLocked`
- 3개 OS CI (테스트·경합 검사·크래시 토처·퍼징·빌드)
- CLI 설정 파일·`BANGDB_*` 환경 변수·키/비밀번호 파일, `-print-config`
- 서버 모드 기본 쿼리 타임아웃 60초, HTTP 타임아웃·동시 실행 제한, 비밀번호 없는 서버 경고
- `PRAGMA` (`user_version`, `table_info`, `index_list`, `index_info`, `table_list`, `integrity_check`, `foreign_keys`, `journal_mode`, `page_count`, `page_size`), `DB.Migrate`
- 파일 포맷 호환 픽스처 테스트, 호환성 정책 문서
- **정확한 `DECIMAL(p,s)`/`NUMERIC(p,s)`** (최대 18자리, 반올림·자릿수 검사, 정확한 합계·평균, 인덱스 지원), `CAST(x AS DECIMAL(p,s))`
- 계정·역할(read/write/admin, PBKDF2 해시 계정 파일, `-add-user`)을 서버·HTTP에 적용
- `/metrics`(Prometheus), 구조화 로그(`log_format`, `log_level`), 웹 콘솔(`/`)
- 정기 백업 + 백업 검증(`StartBackups`, `VerifyBackup`, `backup_dir`/`backup_interval`/`backup_keep`)
- 트리거(BEFORE/AFTER, INSERT/UPDATE OF/DELETE, WHEN, NEW/OLD, RAISE), 덤프·SQLite 덤프 가져오기에 포함
- 부분 인덱스 `CREATE [UNIQUE] INDEX ... WHERE 조건` (예: 삭제되지 않은 행만 이메일 유일). 질의 조건이 인덱스 조건을 포함할 때만 플래너가 사용
- 복제본이 받은 프레임을 묶어 fsync 1회로 적용(느린 디스크에서 지연 감소)
- **메모리보다 큰 트랜잭션**: 쓰기 트랜잭션이 바꾼 페이지가 `Options.TxMemory`(CLI `tx_memory`, 기본 64 MiB)를 넘으면 임시 파일로 옮기고 커밋 때 WAL로 스트리밍. 이전에는 1천만 행 표에서 `DELETE` 10%(100만 행) 한 문장이 메모리 14 GB를 써 OOM으로 종료됐음. `/metrics`에 `tx_spills_total`
- 체크포인트·WAL 복구를 4,096페이지 단위로 스트리밍: 큰 커밋이나 VACUUM 뒤 WAL 전체를 메모리에 올리던 문제 수정(2M 행 VACUUM 최대 RSS 1.7 GB → 0.5 GB). 큰 WAL을 남기고 비정상 종료한 DB도 적은 메모리로 열림
- 1,000만 행 `UPDATE`/`DELETE`가 대상 행 전체를 메모리에 모으지 않음(앞의 4,096행만 보관, 나머지는 rowid로 다시 읽음)
- VACUUM 후에도 누적 통계(커밋·체크포인트·페이지 읽기 수)가 0으로 돌아가지 않음
- 대용량·장시간 시험(`TestScale` 1천만 행, `TestSoak`), 단계별 최대 메모리 보고. 결과는 docs/ROADMAP.md 7절
- Windows: 데이터 밖 1바이트 잠금(다른 프로그램이 파일을 읽을 수 있음), 디렉터리 fsync 생략, 파일 교체 재시도

## 0.6 — 운영·분산

- HTTP/JSON API (`httpapi`, `-http`), 빌드 버전 표기(`scripts/build.sh`, `-version`)
- 서버 모드(`server`/`client`, `bangdb://` DSN), 저장 데이터 암호화, 반동기 복제·펜싱·PITR
- 관측성(`Stats`, 슬로우 쿼리, `EXPLAIN ANALYZE`), 덤프·SQLite 가져오기·CSV
- 윈도우·JSON 함수, `ANALYZE`·조인 순서·covering index, `Prepare`, 시계열 compaction, 메모리 테이블 persist

## 0.5 이전

관계형 코어(WAL·B+트리·SQL·플래너·트랜잭션), 백업·미러링, 저장 엔진 인터페이스, 인메모리 테이블, 시계열 테이블. 자세한 내용은 [docs/ROADMAP.md](docs/ROADMAP.md).

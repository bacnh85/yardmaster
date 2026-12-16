// Package store persists request records to SQLite with an async batch writer.
package store

import (
	"database/sql"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Record is one request observation.
type Record struct {
	Ts        int64 // unix millis
	Key       string
	Model     string
	Provider  string
	Status    int
	Stream    bool
	TTFTms    float64
	DurMs     float64
	TokIn     int
	TokOut    int
	CacheRead int
	CacheWrt  int
	CostUSD   float64
	Err       string
	Attempts  int
	QueueMs   float64 // dispatch-throttle wait (0 = dispatched immediately)
}

type Store struct {
	db   *sql.DB
	rdb  *sql.DB // concurrent read-only WAL pool (equals db for :memory:)
	ch   chan *Record
	wg   sync.WaitGroup
	done chan struct{}
}

func (s *Store) readDB() *sql.DB {
	if s.rdb != nil {
		return s.rdb
	}
	return s.db
}

func sqliteDSN(path, pragmas string) string {
	if strings.Contains(path, "?") {
		return path + "&" + pragmas
	}
	return path + "?" + pragmas
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // ponytail: single writer conn; WAL + batching is plenty at this scale
	for _, ddl := range schema {
		if _, err := db.Exec(ddl); err != nil {
			db.Close()
			return nil, err
		}
	}
	applyColumnMigrations(db)
	rdb := db
	if path != "" && !strings.Contains(path, ":memory:") && !strings.Contains(path, "mode=memory") {
		rdb, err = sql.Open("sqlite", sqliteDSN(path, "_pragma=busy_timeout(5000)&_pragma=query_only(ON)"))
		if err != nil {
			db.Close()
			return nil, err
		}
		rdb.SetMaxOpenConns(4)
		if err := rdb.Ping(); err != nil {
			rdb.Close()
			db.Close()
			return nil, err
		}
	}
	s := &Store{db: db, rdb: rdb, ch: make(chan *Record, 4096), done: make(chan struct{})}
	s.wg.Add(1)
	go s.run()
	// the DB holds oauth tokens — owner-only perms (best effort for pre-existing files)
	_ = os.Chmod(path, 0o600)
	_ = os.Chmod(path+"-wal", 0o600)
	_ = os.Chmod(path+"-shm", 0o600)
	return s, nil
}

var schema = []string{
	`CREATE TABLE IF NOT EXISTS requests (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts INTEGER NOT NULL,
		key_name TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		provider TEXT NOT NULL DEFAULT '',
		status INTEGER NOT NULL DEFAULT 0,
		stream INTEGER NOT NULL DEFAULT 0,
		ttft_ms REAL NOT NULL DEFAULT 0,
		dur_ms REAL NOT NULL DEFAULT 0,
		tok_in INTEGER NOT NULL DEFAULT 0,
		tok_out INTEGER NOT NULL DEFAULT 0,
		cache_read INTEGER NOT NULL DEFAULT 0,
		cache_write INTEGER NOT NULL DEFAULT 0,
		cost_usd REAL NOT NULL DEFAULT 0,
		err TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 1
	)`,
	`CREATE INDEX IF NOT EXISTS idx_requests_ts ON requests(ts)`,
	`CREATE INDEX IF NOT EXISTS idx_requests_model ON requests(model)`,
	`CREATE INDEX IF NOT EXISTS idx_requests_provider ON requests(provider)`,
	// keys-page last-used + BreakdownBy("key_name") group by an unindexed
	// column without this (full scan per dashboard load, growing with history)
	`CREATE INDEX IF NOT EXISTS idx_requests_key_name ON requests(key_name)`,
	`CREATE TABLE IF NOT EXISTS oauth_tokens (
		provider TEXT NOT NULL,
		acct TEXT NOT NULL,
		access_token TEXT NOT NULL DEFAULT '',
		refresh_token TEXT NOT NULL DEFAULT '',
		expires_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider, acct)
	)`,
	// static-key cooldown windows survive restarts (AttachCooldownStore in
	// package provider); one live window per target, reason is provenance
	`CREATE TABLE IF NOT EXISTS cooldowns (
		provider TEXT NOT NULL,
		key TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		until INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider, key)
	)`,
	// admin dashboard sessions (password + OIDC) keyed by SHA-256 token hash
	// so restarts/deploys do not force re-login.
	`CREATE TABLE IF NOT EXISTS admin_sessions (
		token_hash TEXT PRIMARY KEY,
		auth_type TEXT NOT NULL DEFAULT 'password',
		subject TEXT NOT NULL DEFAULT '',
		email TEXT NOT NULL DEFAULT '',
		name TEXT NOT NULL DEFAULT '',
		expires_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_admin_sessions_exp ON admin_sessions(expires_at)`,
}

// ensureQueueMsCol adds requests.queue_ms to databases created before the
// dispatch-throttle observability change. Idempotent: PRAGMA check + ALTER,
// runs per boot. Later columns go here too (append an ensure*Col call).
const ensureQueueMsCol = `requests:queue_ms:REAL NOT NULL DEFAULT 0`

func applyColumnMigrations(db *sql.DB) {
	for _, spec := range []string{ensureQueueMsCol} {
		table, rest, ok := strings.Cut(spec, ":")
		if !ok {
			continue
		}
		col, def, _ := strings.Cut(rest, ":")
		rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			log.Printf("store: migrate pragma %s: %v", table, err)
			continue
		}
		found := false
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull int
			var dflt any
			var pk int
			if rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk) == nil && name == col {
				found = true
			}
		}
		rows.Close()
		if !found {
			if _, err := db.Exec("ALTER TABLE " + table + " ADD COLUMN " + col + " " + def); err != nil {
				log.Printf("store: migrate add %s.%s: %v", table, col, err)
			} else {
				log.Printf("store: migrated %s.%s", table, col)
			}
		}
	}
}

func (s *Store) Submit(r *Record) {
	if s == nil {
		return
	}
	select {
	case s.ch <- r:
	default: // ponytail: drop under extreme backlog rather than block the hot path
	}
}

func (s *Store) run() {
	defer s.wg.Done()
	const batch = 200
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	buf := make([]*Record, 0, batch)
	flush := func() {
		if len(buf) == 0 {
			return
		}
		tx, err := s.db.Begin()
		if err != nil {
			log.Printf("store: tx begin: %v", err)
			buf = buf[:0]
			return
		}
		for _, r := range buf {
			_, err := tx.Exec(`INSERT INTO requests
				(ts,key_name,model,provider,status,stream,ttft_ms,dur_ms,tok_in,tok_out,cache_read,cache_write,cost_usd,err,attempts,queue_ms)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				r.Ts, r.Key, r.Model, r.Provider, r.Status, b2i(r.Stream), r.TTFTms, r.DurMs,
				r.TokIn, r.TokOut, r.CacheRead, r.CacheWrt, r.CostUSD, r.Err, r.Attempts, r.QueueMs)
			if err != nil {
				log.Printf("store: insert: %v", err)
			}
		}
		if err := tx.Commit(); err != nil {
			log.Printf("store: commit: %v", err)
		}
		buf = buf[:0]
	}
	for {
		select {
		case r := <-s.ch:
			buf = append(buf, r)
			if len(buf) >= batch {
				flush()
			}
		case <-tick.C:
			flush()
		case <-s.done:
			// drain everything already accepted, then final flush
			for {
				select {
				case r := <-s.ch:
					buf = append(buf, r)
					if len(buf) >= batch {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// ---- oauth token persistence (survives restarts; refresh tokens rotate) ----

// LoadOAuth returns stored tokens for an account; zero values when absent.
func (s *Store) LoadOAuth(providerName, acct string) (access, refresh string, expiresAt int64) {
	if s == nil {
		return "", "", 0
	}
	err := s.readDB().QueryRow(`SELECT access_token, refresh_token, expires_at FROM oauth_tokens WHERE provider=? AND acct=?`,
		providerName, acct).Scan(&access, &refresh, &expiresAt)
	if err != nil {
		return "", "", 0
	}
	return access, refresh, expiresAt
}

// SaveOAuth persists refreshed tokens (called on the refresh path only — rare).
func (s *Store) SaveOAuth(providerName, acct, access, refresh string, expiresAt int64) {
	if s == nil {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO oauth_tokens (provider,acct,access_token,refresh_token,expires_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(provider,acct) DO UPDATE SET access_token=excluded.access_token,
		refresh_token=excluded.refresh_token, expires_at=excluded.expires_at`,
		providerName, acct, access, refresh, expiresAt)
}

// DeleteOAuth drops an account's persisted tokens — called when the account
// is removed from config so a stale refresh token cannot outlive it.
func (s *Store) DeleteOAuth(providerName, acct string) error {
	if s == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM oauth_tokens WHERE provider=? AND acct=?`, providerName, acct)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- cooldown persistence (survives restarts; static keys only) ----

// CooldownRow is one persisted cooldown window.
type CooldownRow struct {
	Provider string
	Key      string
	Reason   string
	Until    time.Time
}

// SaveCooldown upserts a live window (unix-second granularity). Zero-or-past
// until clears the row — a Reset must not leave a cooling key behind.
// Direct exec, no batching: cooldown writes are rare (a Reset per success
// is a cheap indexed DELETE).
func (s *Store) SaveCooldown(provider, key, reason string, until time.Time) error {
	if s == nil {
		return nil
	}
	if until.IsZero() || !until.After(time.Now()) {
		_, err := s.db.Exec(`DELETE FROM cooldowns WHERE provider=? AND key=?`, provider, key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO cooldowns (provider,key,reason,until) VALUES (?,?,?,?)
		ON CONFLICT(provider,key) DO UPDATE SET reason=excluded.reason, until=excluded.until`,
		provider, key, reason, until.Unix())
	return err
}

// LoadCooldowns returns every persisted window; empty (nil) when none.
func (s *Store) LoadCooldowns() ([]CooldownRow, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.readDB().Query(`SELECT provider, key, reason, until FROM cooldowns`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CooldownRow
	for rows.Next() {
		var r CooldownRow
		var until int64
		if err := rows.Scan(&r.Provider, &r.Key, &r.Reason, &until); err != nil {
			return nil, err
		}
		r.Until = time.Unix(until, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Close drains pending records and closes the DB.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	close(s.done)
	s.wg.Wait()
	if s.rdb != nil && s.rdb != s.db {
		_ = s.rdb.Close()
	}
	return s.db.Close()
}

// DeleteOlderThan prunes request rows older than d (0 = nothing). Returns the
// rows removed. Uses idx_requests_ts; the freed pages are reused, the file
// only shrinks on VACUUM.
func (s *Store) DeleteOlderThan(d time.Duration) (int64, error) {
	if s == nil || d <= 0 {
		return 0, nil
	}
	res, err := s.db.Exec(`DELETE FROM requests WHERE ts < ?`, time.Now().Add(-d).UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---- queries (admin API) ----

type Summary struct {
	Requests       int64         `json:"requests"`
	Errors         int64         `json:"errors"`
	TokIn          int64         `json:"tok_in"`
	TokOut         int64         `json:"tok_out"`
	CacheRead      int64         `json:"cache_read"`
	CacheWrite     int64         `json:"cache_write"`
	CachedRequests int64         `json:"cached_requests"` // requests with cache_read > 0
	CacheSavedUSD  float64       `json:"cache_saved_usd"` // computed in the server layer (needs per-model prices)
	CostUSD        float64       `json:"cost_usd"`
	TTFTp50        *float64      `json:"ttft_p50_ms"`
	TTFTp95        *float64      `json:"ttft_p95_ms"`
	AvgDurMs       float64       `json:"avg_dur_ms"`
	Bucket         string        `json:"bucket"`
	Series         []SeriesPoint `json:"series"`
}

type SeriesPoint struct {
	Bucket   int64   `json:"ts"` // unix millis of bucket start
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	TokIn    int64   `json:"tok_in"`
	TokOut   int64   `json:"tok_out"`
	CacheRd  int64   `json:"cache_read"` // cached-vs-fresh chart; cache-exclusive like TokIn
	Cost     float64 `json:"cost"`
}

// SummarySince aggregates requests in the last `d`, bucketed for the chart.
func (s *Store) SummarySince(d time.Duration, bucket string) (*Summary, error) {
	since := time.Now().Add(-d).UnixMilli()
	sum := &Summary{Bucket: bucket}
	var ttfts []float64
	err := s.readDB().QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),0),
			COALESCE(SUM(tok_in),0), COALESCE(SUM(tok_out),0),
			COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0),
			COALESCE(SUM(CASE WHEN cache_read > 0 THEN 1 ELSE 0 END),0),
			COALESCE(SUM(cost_usd),0), COALESCE(AVG(dur_ms),0)
		FROM requests WHERE ts >= ?`, since).
		Scan(&sum.Requests, &sum.Errors, &sum.TokIn, &sum.TokOut,
			&sum.CacheRead, &sum.CacheWrite, &sum.CachedRequests, &sum.CostUSD, &sum.AvgDurMs)
	if err != nil {
		return nil, err
	}
	// percentiles scan and sort the whole window; skip collection entirely for
	// long windows (the 12-month Usage heatmap fetch): the cost is loading and
	// sorting every ttft row in the window, so don't even collect them.
	// LatencyTab only ever asks for 24h. Same user-visible contract as an
	// empty window: cards render "–".
	if d <= 30*24*time.Hour {
		rows, err := s.readDB().Query(`SELECT ttft_ms FROM requests WHERE ts >= ? AND ttft_ms > 0`, since)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v float64
			if rows.Scan(&v) == nil {
				ttfts = append(ttfts, v)
			}
		}
		rows.Close()
		sum.TTFTp50 = percentiles(ttfts, 0.50)[0]
		sum.TTFTp95 = percentiles(ttfts, 0.95)[0]
	}

	group := bucketExpr(bucket)
	rows, err := s.readDB().Query(`SELECT `+group+`, COUNT(*),
			SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),
			COALESCE(SUM(tok_in),0), COALESCE(SUM(tok_out),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(cost_usd),0)
		FROM requests WHERE ts >= ? GROUP BY 1 ORDER BY 1`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p SeriesPoint
		if err := rows.Scan(&p.Bucket, &p.Requests, &p.Errors, &p.TokIn, &p.TokOut, &p.CacheRd, &p.Cost); err == nil {
			sum.Series = append(sum.Series, p)
		}
	}
	if sum.Series == nil {
		sum.Series = []SeriesPoint{}
	}
	return sum, nil
}

// bucketExpr maps a bucket name to its SQL grouping expression ("minute" |
// "hour" | "day"; anything else = hour). Shared by SummarySince and the
// per-model time series.
func bucketExpr(bucket string) string {
	switch bucket {
	case "minute":
		return "ts/60000*60000"
	case "day":
		return "ts/86400000*86400000"
	}
	return "ts/3600000*3600000"
}

// ModelSeriesPoint is one model's token/cost totals inside one time bucket.
type ModelSeriesPoint struct {
	Bucket int64   `json:"ts"` // unix millis of bucket start
	Model  string  `json:"model"`
	TokIn  int64   `json:"tok_in"`
	TokOut int64   `json:"tok_out"`
	Cost   float64 `json:"cost"`
}

// TimeSeriesByModel groups tok/cost by (bucket, model) — the Usage tab's
// top-models-over-time chart. TokIn stays cache-exclusive, matching SeriesPoint.
func (s *Store) TimeSeriesByModel(d time.Duration, bucket string) ([]ModelSeriesPoint, error) {
	since := time.Now().Add(-d).UnixMilli()
	rows, err := s.readDB().Query(`SELECT `+bucketExpr(bucket)+`, model,
			COALESCE(SUM(tok_in),0), COALESCE(SUM(tok_out),0), COALESCE(SUM(cost_usd),0)
		FROM requests WHERE ts >= ? GROUP BY 1, 2 ORDER BY 1`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelSeriesPoint{}
	for rows.Next() {
		var p ModelSeriesPoint
		if err := rows.Scan(&p.Bucket, &p.Model, &p.TokIn, &p.TokOut, &p.Cost); err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

type Row struct {
	ID        int64   `json:"id"`
	Ts        int64   `json:"ts"`
	Key       string  `json:"key"`
	Model     string  `json:"model"`
	Provider  string  `json:"provider"`
	Status    int     `json:"status"`
	Stream    bool    `json:"stream"`
	TTFTms    float64 `json:"ttft_ms"`
	DurMs     float64 `json:"dur_ms"`
	TokIn     int     `json:"tok_in"`
	TokOut    int     `json:"tok_out"`
	CacheRead int     `json:"cache_read"`
	CacheWrt  int     `json:"cache_write"`
	CostUSD   float64 `json:"cost_usd"`
	Err       string  `json:"err"`
	Attempts  int     `json:"attempts"`
	QueueMs   float64 `json:"queue_ms"`
}

// Recent returns up to limit rows, newest first. before > 0 pages strictly
// older than that id — keyset, not OFFSET: rows land constantly, and an offset
// would duplicate/skip them mid-scroll.
func (s *Store) Recent(limit int, before int64) ([]Row, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	q := `SELECT id,ts,key_name,model,provider,status,stream,ttft_ms,dur_ms,
		tok_in,tok_out,cache_read,cache_write,cost_usd,err,attempts,queue_ms
		FROM requests`
	args := []any{}
	if before > 0 {
		q += ` WHERE id < ?`
		args = append(args, before)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.readDB().Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Row, 0, limit)
	for rows.Next() {
		var r Row
		var stream int
		if err := rows.Scan(&r.ID, &r.Ts, &r.Key, &r.Model, &r.Provider, &r.Status, &stream,
			&r.TTFTms, &r.DurMs, &r.TokIn, &r.TokOut, &r.CacheRead, &r.CacheWrt,
			&r.CostUSD, &r.Err, &r.Attempts, &r.QueueMs); err == nil {
			r.Stream = stream == 1
			out = append(out, r)
		}
	}
	return out, nil
}

type Breakdown struct {
	Name       string   `json:"name"`
	Requests   int64    `json:"requests"`
	Errors     int64    `json:"errors"`
	TokIn      int64    `json:"tok_in"`
	TokOut     int64    `json:"tok_out"`
	CacheRd    int64    `json:"cache_read"`
	CacheWrt   int64    `json:"cache_write"`     // totalInput needs it: card/table reconciliation
	CachedReqs int64    `json:"cached_requests"` // requests with cache_read > 0
	Cost       float64  `json:"cost"`
	TTFTp50    *float64 `json:"ttft_p50_ms"`
}

// BreakdownBy groups usage over a period by column ("model"|"provider"|"key_name").
func (s *Store) BreakdownBy(col string, d time.Duration) ([]Breakdown, error) {
	if col != "model" && col != "provider" && col != "key_name" {
		return nil, sql.ErrNoRows
	}
	since := time.Now().Add(-d).UnixMilli()
	rows, err := s.readDB().Query(`SELECT `+col+`, COUNT(*),
			SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),
			COALESCE(SUM(tok_in),0), COALESCE(SUM(tok_out),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0),
			COALESCE(SUM(CASE WHEN cache_read > 0 THEN 1 ELSE 0 END),0),
			COALESCE(SUM(cost_usd),0)
		FROM requests WHERE ts >= ? GROUP BY 1 ORDER BY COUNT(*) DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Breakdown, 0)
	for rows.Next() {
		var b Breakdown
		if err := rows.Scan(&b.Name, &b.Requests, &b.Errors, &b.TokIn, &b.TokOut, &b.CacheRd, &b.CacheWrt, &b.CachedReqs, &b.Cost); err == nil {
			out = append(out, b)
		}
	}
	// ttft p50 per group (small scale: one extra query)
	ttrows, err := s.readDB().Query(`SELECT `+col+`, ttft_ms FROM requests WHERE ts >= ? AND ttft_ms > 0`, since)
	if err != nil {
		return out, nil
	}
	defer ttrows.Close()
	byGroup := map[string][]float64{}
	for ttrows.Next() {
		var g string
		var v float64
		if ttrows.Scan(&g, &v) == nil {
			byGroup[g] = append(byGroup[g], v)
		}
	}
	for i := range out {
		out[i].TTFTp50 = percentiles(byGroup[out[i].Name], 0.5)[0]
	}
	return out, nil
}

// ComboUsageRow is one (combo model, provider) slice of combo traffic: which
// member of combo/<name> served what over the window.
type ComboUsageRow struct {
	ComboID   string   `json:"combo"`
	Provider  string   `json:"provider"`
	Requests  int64    `json:"requests"`
	Errors    int64    `json:"errors"`
	TokIn     int64    `json:"tok_in"`
	TokOut    int64    `json:"tok_out"`
	CacheRd   int64    `json:"cache_read"`
	Cost      float64  `json:"cost"`
	Failovers int64    `json:"failovers"` // requests with attempts > 1 (member skip)
	AvgTries  float64  `json:"avg_attempts"`
	TTFTp50   *float64 `json:"ttft_p50_ms"`
}

// ComboUsageSince groups combo-prefixed traffic by (model, provider) over a
// window — the routing analytics behind the dashboard Combos tab. No schema
// change: Record.Model already carries the virtual combo id and Record.Provider
// the member that served.
func (s *Store) ComboUsageSince(d time.Duration) ([]ComboUsageRow, error) {
	since := time.Now().Add(-d).UnixMilli()
	rows, err := s.readDB().Query(`SELECT model, provider, COUNT(*),
			SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END),
			COALESCE(SUM(tok_in),0), COALESCE(SUM(tok_out),0), COALESCE(SUM(cache_read),0),
			COALESCE(SUM(cost_usd),0),
			SUM(CASE WHEN attempts > 1 THEN 1 ELSE 0 END),
			AVG(attempts)
		FROM requests WHERE ts >= ? AND model LIKE 'combo/%' GROUP BY model, provider ORDER BY model, COUNT(*) DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ComboUsageRow, 0)
	for rows.Next() {
		var r ComboUsageRow
		if err := rows.Scan(&r.ComboID, &r.Provider, &r.Requests, &r.Errors, &r.TokIn, &r.TokOut, &r.CacheRd, &r.Cost, &r.Failovers, &r.AvgTries); err == nil {
			out = append(out, r)
		}
	}
	// ttft p50 per (model, provider) — same small-scale second pass as BreakdownBy,
	// and the same long-window rule as SummarySince: the percentile pass is
	// a full scan + sort of every ttft row in the window, and this endpoint is
	// polled, so skip collection entirely past 30d. Same user-visible contract
	// as an empty window ("–").
	if d > 30*24*time.Hour {
		return out, nil
	}
	ttrows, err := s.readDB().Query(`SELECT model, provider, ttft_ms FROM requests WHERE ts >= ? AND model LIKE 'combo/%' AND ttft_ms > 0`, since)
	if err != nil {
		return out, nil
	}
	defer ttrows.Close()
	byGroup := map[string][]float64{}
	for ttrows.Next() {
		var m, p string
		var v float64
		if ttrows.Scan(&m, &p, &v) == nil {
			byGroup[m+"\x00"+p] = append(byGroup[m+"\x00"+p], v)
		}
	}
	for i := range out {
		out[i].TTFTp50 = percentiles(byGroup[out[i].ComboID+"\x00"+out[i].Provider], 0.5)[0]
	}
	return out, nil
}

func percentiles(v []float64, ps ...float64) []*float64 {
	out := make([]*float64, len(ps))
	if len(v) == 0 {
		return out
	}
	// ponytail: was an insertion sort (O(n²)); sort.Float64s is stdlib and the
	// same in-place semantics. Matters because this runs on polled endpoints.
	sort.Float64s(v)
	for i, p := range ps {
		idx := int(p * float64(len(v)-1))
		x := v[idx]
		out[i] = &x
	}
	return out
}

// CacheTokenRow is one model's cached-token totals — the light query the
// server prices into cache_saved_usd. Deliberately NOT BreakdownBy("model"):
// that carries the per-group TTFT percentile pass (full window scan + sort),
// which must not run on every polled summary.
type CacheTokenRow struct {
	Model      string
	CacheRead  int64
	CacheWrite int64
}

func (s *Store) CacheTokensByModel(d time.Duration) ([]CacheTokenRow, error) {
	since := time.Now().Add(-d).UnixMilli()
	rows, err := s.readDB().Query(`SELECT model, COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
		FROM requests WHERE ts >= ? GROUP BY model`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CacheTokenRow{}
	for rows.Next() {
		var r CacheTokenRow
		if err := rows.Scan(&r.Model, &r.CacheRead, &r.CacheWrite); err == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// KeyLastUsed returns key_name -> newest request ts (unix ms) for the inbound
// keys page ("last used" column). Keys never seen in a request are absent.
func (s *Store) KeyLastUsed() (map[string]int64, error) {
	out := map[string]int64{}
	if s == nil {
		return out, nil
	}
	rows, err := s.readDB().Query(`SELECT key_name, MAX(ts) FROM requests GROUP BY key_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var ts int64
		if rows.Scan(&name, &ts) == nil && name != "" {
			out[name] = ts
		}
	}
	return out, nil
}

// MonthSpend sums spend for one inbound key since sinceUnixMS — the number
// enforcement caches per key for budget gating. cost_usd rows land via the
// async batch writer, so this lags by the flush interval; that skew is
// acceptable for a spend cap.
func (s *Store) MonthSpend(keyName string, sinceUnixMS int64) (float64, error) {
	if s == nil {
		return 0, nil
	}
	var total float64
	err := s.readDB().QueryRow(`SELECT COALESCE(SUM(cost_usd),0) FROM requests WHERE key_name=? AND ts>=?`,
		keyName, sinceUnixMS).Scan(&total)
	return total, err
}

// RenameKey re-attributes request history after an inbound key rename, so
// last-used and the Usage breakdown follow the key instead of splitting into
// two buckets (history is name-addressed, not id-addressed).
func (s *Store) RenameKey(oldName, newName string) error {
	if s == nil || oldName == "" || newName == "" || oldName == newName {
		return nil
	}
	_, err := s.db.Exec(`UPDATE requests SET key_name = ? WHERE key_name = ?`, newName, oldName)
	return err
}

// AdminSession is a persisted admin dashboard session keyed by SHA-256(token).
type AdminSession struct {
	TokenHash string
	AuthType  string // "password" | "oidc"
	Subject   string
	Email     string
	Name      string
	ExpiresAt time.Time
}

// SaveAdminSession upserts an admin session keyed by its token hash.
func (s *Store) SaveAdminSession(sess AdminSession) error {
	if s == nil || s.db == nil || sess.TokenHash == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO admin_sessions
		(token_hash, auth_type, subject, email, name, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		sess.TokenHash, sess.AuthType, sess.Subject, sess.Email, sess.Name, sess.ExpiresAt.Unix())
	return err
}

// LoadAdminSession fetches a live admin session by token hash. Expired sessions
// are evicted from the DB and reported as absent.
func (s *Store) LoadAdminSession(tokenHash string) (AdminSession, bool, error) {
	if s == nil || s.db == nil || tokenHash == "" {
		return AdminSession{}, false, nil
	}
	var out AdminSession
	var expUnix int64
	err := s.readDB().QueryRow(`SELECT token_hash, auth_type, subject, email, name, expires_at
		FROM admin_sessions WHERE token_hash = ?`, tokenHash).
		Scan(&out.TokenHash, &out.AuthType, &out.Subject, &out.Email, &out.Name, &expUnix)
	if err == sql.ErrNoRows {
		return AdminSession{}, false, nil
	}
	if err != nil {
		return AdminSession{}, false, err
	}
	out.ExpiresAt = time.Unix(expUnix, 0)
	if !time.Now().Before(out.ExpiresAt) {
		_, _ = s.db.Exec(`DELETE FROM admin_sessions WHERE token_hash = ?`, tokenHash)
		return AdminSession{}, false, nil
	}
	return out, true, nil
}

// DeleteAdminSession removes one admin session (on logout).
func (s *Store) DeleteAdminSession(tokenHash string) error {
	if s == nil || s.db == nil || tokenHash == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteAdminSessionsByType removes all admin sessions for a given auth_type
// (e.g. "password" or "oidc") on password rotation or SSO policy change.
func (s *Store) DeleteAdminSessionsByType(authType string) error {
	if s == nil || s.db == nil || authType == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE auth_type = ?`, authType)
	return err
}

// PruneAdminSessions deletes all expired admin sessions as of now.
func (s *Store) PruneAdminSessions(now time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM admin_sessions WHERE expires_at <= ?`, now.Unix())
	return err
}

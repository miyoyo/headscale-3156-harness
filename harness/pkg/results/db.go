// Package results manages the SQLite results database for a single benchmark run.
package results

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// DB holds an open results database for one version run.
type DB struct {
	db      *sql.DB
	version string
}

// Open opens (or creates) a results database at the given path.
func Open(path, version string) (*DB, error) {
	db, err := sql.Open("sqlite", path+"?_journal=DELETE&_synchronous=NORMAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	r := &DB{db: db, version: version}
	if err := r.init(); err != nil {
		db.Close()
		return nil, err
	}
	return r, nil
}

// OpenForVersion opens results/{version}.db in the given resultsDir.
func OpenForVersion(resultsDir, version string) (*DB, error) {
	safe := safeName(version)
	path := filepath.Join(resultsDir, safe+".db")
	return Open(path, version)
}

func safeName(s string) string {
	out := make([]byte, len(s))
	for i, c := range []byte(s) {
		if c == '/' || c == ':' || c == ' ' {
			out[i] = '_'
		} else {
			out[i] = c
		}
	}
	return string(out)
}

func (r *DB) init() error {
	_, err := r.db.Exec(`
CREATE TABLE IF NOT EXISTS run_info (
	version       TEXT NOT NULL,
	started_at    INTEGER NOT NULL,
	finished_at   INTEGER,
	node_count    INTEGER,
	rule_count    INTEGER,
	real_clients  INTEGER
);

CREATE TABLE IF NOT EXISTS registrations (
	node_index    INTEGER PRIMARY KEY,
	node_id       TEXT,
	machine_key   TEXT,
	node_key      TEXT,
	user_name     TEXT,
	tags          TEXT,
	register_ms   INTEGER,
	map_ms        INTEGER,
	success       INTEGER DEFAULT 0,
	error_msg     TEXT
);

CREATE TABLE IF NOT EXISTS map_snapshots (
	node_index          INTEGER,
	node_id             TEXT,
	client_type         TEXT,
	peer_count          INTEGER,
	filter_rule_count   INTEGER,
	map_response_json   TEXT,
	netmap_json         TEXT,
	captured_at         INTEGER
);

CREATE TABLE IF NOT EXISTS headscale_metrics (
	name          TEXT,
	labels        TEXT,
	value         REAL,
	collected_at  INTEGER
);

CREATE INDEX IF NOT EXISTS idx_map_snapshots_node ON map_snapshots(node_index);
CREATE INDEX IF NOT EXISTS idx_map_snapshots_type ON map_snapshots(client_type);
`)
	return err
}

// Close closes the database.
func (r *DB) Close() error { return r.db.Close() }

// StartRun records the beginning of a benchmark run.
func (r *DB) StartRun(nodeCount, ruleCount, realClients int) error {
	_, err := r.db.Exec(
		`INSERT INTO run_info(version, started_at, node_count, rule_count, real_clients) VALUES(?,?,?,?,?)`,
		r.version, time.Now().UnixMilli(), nodeCount, ruleCount, realClients,
	)
	return err
}

// FinishRun records the end time.
func (r *DB) FinishRun() error {
	_, err := r.db.Exec(`UPDATE run_info SET finished_at=? WHERE finished_at IS NULL`, time.Now().UnixMilli())
	return err
}

// RegistrationResult is one node's registration outcome.
type RegistrationResult struct {
	NodeIndex  int
	NodeID     string
	MachineKey string
	NodeKey    string
	UserName   string
	Tags       []string
	RegisterMs int64
	MapMs      int64
	Success    bool
	ErrorMsg   string
}

// SaveRegistration stores one node's result.
func (r *DB) SaveRegistration(res RegistrationResult) error {
	tags, _ := json.Marshal(res.Tags)
	success := 0
	if res.Success {
		success = 1
	}
	_, err := r.db.Exec(
		`INSERT OR REPLACE INTO registrations
		(node_index, node_id, machine_key, node_key, user_name, tags, register_ms, map_ms, success, error_msg)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		res.NodeIndex, res.NodeID, res.MachineKey, res.NodeKey,
		res.UserName, string(tags), res.RegisterMs, res.MapMs,
		success, res.ErrorMsg,
	)
	return err
}

// MapSnapshot is a recorded map response.
type MapSnapshot struct {
	NodeIndex        int
	NodeID           string
	ClientType       string // "fake" or "real"
	PeerCount        int
	FilterRuleCount  int
	MapResponseJSON  string
	NetmapJSON       string
}

// SaveMapSnapshot stores a map response snapshot.
func (r *DB) SaveMapSnapshot(s MapSnapshot) error {
	_, err := r.db.Exec(
		`INSERT INTO map_snapshots
		(node_index, node_id, client_type, peer_count, filter_rule_count, map_response_json, netmap_json, captured_at)
		VALUES(?,?,?,?,?,?,?,?)`,
		s.NodeIndex, s.NodeID, s.ClientType, s.PeerCount, s.FilterRuleCount,
		s.MapResponseJSON, s.NetmapJSON, time.Now().UnixMilli(),
	)
	return err
}

// SaveMetric stores one Prometheus metric sample.
func (r *DB) SaveMetric(name, labels string, value float64) error {
	_, err := r.db.Exec(
		`INSERT INTO headscale_metrics(name, labels, value, collected_at) VALUES(?,?,?,?)`,
		name, labels, value, time.Now().UnixMilli(),
	)
	return err
}

// LoadMapSnapshots returns all fake-client map snapshots ordered by node_index.
func (r *DB) LoadMapSnapshots(clientType string) ([]MapSnapshot, error) {
	rows, err := r.db.Query(
		`SELECT node_index, node_id, client_type, peer_count, filter_rule_count, map_response_json, netmap_json
		 FROM map_snapshots WHERE client_type=? ORDER BY node_index`,
		clientType,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []MapSnapshot
	for rows.Next() {
		var s MapSnapshot
		if err := rows.Scan(&s.NodeIndex, &s.NodeID, &s.ClientType, &s.PeerCount,
			&s.FilterRuleCount, &s.MapResponseJSON, &s.NetmapJSON); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RegistrationStats returns p50/p95/p99 for registration and map times.
type RegistrationStats struct {
	Count      int
	Failures   int
	RegP50     int64
	RegP95     int64
	RegP99     int64
	MapP50     int64
	MapP95     int64
	MapP99     int64
	TotalSec   float64
}

// GetStats computes timing statistics from saved registrations.
func (r *DB) GetStats() (RegistrationStats, error) {
	var st RegistrationStats

	row := r.db.QueryRow(`SELECT COUNT(*), SUM(CASE WHEN success=0 THEN 1 ELSE 0 END) FROM registrations`)
	if err := row.Scan(&st.Count, &st.Failures); err != nil {
		return st, err
	}

	// p50/p95/p99 for register_ms
	pcts := []struct {
		pct  float64
		dest *int64
	}{
		{0.50, &st.RegP50},
		{0.95, &st.RegP95},
		{0.99, &st.RegP99},
	}
	for _, p := range pcts {
		row := r.db.QueryRow(
			`SELECT register_ms FROM registrations WHERE success=1
			 ORDER BY register_ms LIMIT 1 OFFSET (SELECT CAST(COUNT(*)*? AS INTEGER) FROM registrations WHERE success=1)`,
			p.pct,
		)
		_ = row.Scan(p.dest)
	}

	mapPcts := []struct {
		pct  float64
		dest *int64
	}{
		{0.50, &st.MapP50},
		{0.95, &st.MapP95},
		{0.99, &st.MapP99},
	}
	for _, p := range mapPcts {
		row := r.db.QueryRow(
			`SELECT map_ms FROM registrations WHERE success=1 AND map_ms > 0
			 ORDER BY map_ms LIMIT 1 OFFSET (SELECT CAST(COUNT(*)*? AS INTEGER) FROM registrations WHERE success=1 AND map_ms > 0)`,
			p.pct,
		)
		_ = row.Scan(p.dest)
	}

	// Total elapsed from run_info
	row = r.db.QueryRow(`SELECT (finished_at - started_at) / 1000.0 FROM run_info LIMIT 1`)
	_ = row.Scan(&st.TotalSec)

	return st, nil
}

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
)

// HMI event tables (internal/hmievents): packoutd's event log, one row per line it logged. The line is kept
// whole in raw; the other columns are what the queries filter on. Lines that could not be stored are kept in
// hmi_event_reject with the reason, once each, so nothing a panel sent is lost without a trace.
func init() {
	ddl = append(ddl,
		`CREATE TABLE IF NOT EXISTS hmi_event (
		    ts TIMESTAMPTZ NOT NULL,
		    line TEXT NOT NULL,
		    hmi TEXT NOT NULL DEFAULT '',
		    host TEXT NOT NULL DEFAULT '',
		    boot TEXT NOT NULL,
		    seq BIGINT NOT NULL,
		    kind TEXT NOT NULL DEFAULT '',
		    station TEXT NOT NULL DEFAULT '',
		    page_station TEXT NOT NULL DEFAULT '',
		    module TEXT NOT NULL DEFAULT '',
		    em TEXT NOT NULL DEFAULT '',
		    client TEXT NOT NULL DEFAULT '',
		    who TEXT NOT NULL DEFAULT '',
		    panel TEXT NOT NULL DEFAULT '',
		    user_name TEXT NOT NULL DEFAULT '',
		    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		    raw JSONB NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS hmi_event_reject (
		    line TEXT NOT NULL,
		    hash TEXT NOT NULL,
		    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		    error TEXT NOT NULL,
		    raw TEXT NOT NULL,
		    PRIMARY KEY (line, hash))`,
	)
	hypertables = append(hypertables, [2]string{"hmi_event", "ts"})
	indexes = append(indexes,
		// one row per (boot, seq): a hypertable's unique index must hold its time column, and a line's ts never
		// changes between resends
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_hmi_event_once ON hmi_event (boot, seq, ts)`,
		`CREATE INDEX IF NOT EXISTS idx_hmi_event_line ON hmi_event (line, ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_hmi_event_station ON hmi_event (line, station, ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_hmi_event_page ON hmi_event (line, page_station, ts DESC)`,
	)
}

const insertHMIEvents = `
INSERT INTO hmi_event (ts, line, hmi, host, boot, seq, kind, station, page_station, module, em,
                       client, who, panel, user_name, raw)
SELECT u.ts, $1::text, u.hmi, u.host, u.boot, u.seq, u.kind, u.station, u.page_station, u.module, u.em,
       u.client, u.who, u.panel, u.user_name, u.raw::jsonb
FROM unnest($2::timestamptz[], $3::text[], $4::text[], $5::text[], $6::bigint[], $7::text[], $8::text[],
            $9::text[], $10::text[], $11::text[], $12::text[], $13::text[], $14::text[], $15::text[], $16::text[])
     AS u(ts, hmi, host, boot, seq, kind, station, page_station, module, em, client, who, panel, user_name, raw)
ON CONFLICT DO NOTHING`

// hmiArgs is insertHMIEvents' arguments: the line, then one array per column.
func hmiArgs(line string, rows []hmievents.Row) []any {
	n := len(rows)
	ts, seq := make([]time.Time, n), make([]int64, n)
	text := func(f func(hmievents.Row) string) []string {
		out := make([]string, n)
		for i, r := range rows {
			out[i] = f(r)
		}
		return out
	}
	for i, r := range rows {
		ts[i], seq[i] = r.TS, r.Seq
	}
	return []any{line, ts,
		text(func(r hmievents.Row) string { return r.HMI }),
		text(func(r hmievents.Row) string { return r.Host }),
		text(func(r hmievents.Row) string { return r.Boot }),
		seq,
		text(func(r hmievents.Row) string { return r.Kind }),
		text(func(r hmievents.Row) string { return r.Station }),
		text(func(r hmievents.Row) string { return r.PageStation }),
		text(func(r hmievents.Row) string { return r.Module }),
		text(func(r hmievents.Row) string { return r.EM }),
		text(func(r hmievents.Row) string { return r.Client }),
		text(func(r hmievents.Row) string { return r.Who }),
		text(func(r hmievents.Row) string { return r.Panel }),
		text(func(r hmievents.Row) string { return r.User }),
		text(func(r hmievents.Row) string { return string(r.Raw) }),
	}
}

// InsertHMIEvents implements hmievents.Store. All rows go in one statement, so a batch is stored whole or not
// at all and the forwarder's resend is safe. When the database refuses the batch for its data (a value jsonb or
// an index cannot take), the rows go in one at a time and those it refuses become rejects, so one bad line
// never stalls a panel's forwarder.
func (p *PG) InsertHMIEvents(ctx context.Context, line string, rows []hmievents.Row, rejects []hmievents.Reject) (int, []hmievents.Reject, error) {
	stored := 0
	if len(rows) > 0 {
		tag, err := p.pool.Exec(ctx, insertHMIEvents, hmiArgs(line, rows)...)
		switch {
		case err == nil:
			stored = int(tag.RowsAffected())
		case dataError(err):
			for _, r := range rows {
				tag, err := p.pool.Exec(ctx, insertHMIEvents, hmiArgs(line, []hmievents.Row{r})...)
				if err != nil {
					if !dataError(err) {
						return stored, rejects, err
					}
					rejects = append(rejects, hmievents.Reject{N: r.N, Error: "database: " + err.Error(), Raw: r.Raw})
					continue
				}
				stored += int(tag.RowsAffected())
			}
		default:
			return 0, rejects, err
		}
	}
	if len(rejects) > 0 {
		hash, msg, raw := make([]string, len(rejects)), make([]string, len(rejects)), make([]string, len(rejects))
		for i, r := range rejects {
			hash[i], msg[i], raw[i] = r.Hash(), r.Error, r.Text()
		}
		if _, err := p.pool.Exec(ctx, `
		    INSERT INTO hmi_event_reject (line, hash, error, raw)
		    SELECT $1::text, u.h, u.e, u.r FROM unnest($2::text[], $3::text[], $4::text[]) AS u(h, e, r)
		    ON CONFLICT (line, hash) DO NOTHING`, line, hash, msg, raw); err != nil {
			return stored, rejects, fmt.Errorf("rejects: %w", err)
		}
	}
	return stored, rejects, nil
}

// dataError: the database refused the values (class 22 data exception, class 54 program limit such as an
// index row too large), not the connection or the schema.
func dataError(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "22") || strings.HasPrefix(pe.Code, "54"))
}

// hmiWhere builds the filter's WHERE clause and its arguments.
func hmiWhere(f hmievents.Filter) (string, []any) {
	args := []any{f.Line, f.From, f.To}
	w := []string{"line = $1", "ts >= $2", "ts < $3"}
	add := func(cond string, v any) {
		args = append(args, v)
		w = append(w, strings.ReplaceAll(cond, "$?", fmt.Sprintf("$%d", len(args))))
	}
	if f.Station != "" {
		add("(station = $? OR page_station = $?)", f.Station)
	}
	if f.EM != "" {
		add("em = $?", f.EM)
	}
	if f.Module != "" {
		add("lower(module) = lower($?)", f.Module)
	}
	if f.Who != "" {
		add("$? IN (client, who, panel, user_name)", f.Who)
	}
	if len(f.Kinds) > 0 {
		pats := make([]string, len(f.Kinds))
		for i, k := range f.Kinds {
			pats[i] = likeEscape(k) + "%"
		}
		add("kind LIKE ANY($?::text[])", pats)
	}
	return strings.Join(w, " AND "), args
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// HMIEvents implements hmievents.Store.
func (p *PG) HMIEvents(ctx context.Context, f hmievents.Filter) ([]json.RawMessage, int, error) {
	where, args := hmiWhere(f)
	var total int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM hmi_event WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	dir := "DESC"
	if f.Asc {
		dir = "ASC"
	}
	args = append(args, f.Limit, f.Offset)
	rows, err := p.pool.Query(ctx, fmt.Sprintf(`
	    SELECT raw || CASE WHEN station <> '' OR page_station <> '' OR em <> '' THEN
	                jsonb_build_object('_emhub', jsonb_strip_nulls(jsonb_build_object(
	                    'station', NULLIF(station, ''), 'page_station', NULLIF(page_station, ''), 'em', NULLIF(em, ''))))
	              ELSE '{}'::jsonb END
	    FROM hmi_event WHERE %s
	    ORDER BY ts %s, boot, seq %s LIMIT $%d OFFSET $%d`, where, dir, dir, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, 0, err
		}
		out = append(out, json.RawMessage(b))
	}
	return out, total, rows.Err()
}

// HMIEventsIn implements hmievents.Store: one round trip for every span.
func (p *PG) HMIEventsIn(ctx context.Context, line string, spans []hmievents.Span, per int) ([][]hmievents.Event, error) {
	from, to, st := make([]time.Time, len(spans)), make([]time.Time, len(spans)), make([]string, len(spans))
	for i, s := range spans {
		from[i], to[i], st[i] = s.From, s.To, s.Station
	}
	rows, err := p.pool.Query(ctx, `
	    SELECT w.i, e.ts, e.kind, e.station, e.page_station, e.em, e.who, e.client <> '', COALESCE(e.raw->'data', 'null'::jsonb)
	    FROM unnest($2::timestamptz[], $3::timestamptz[], $4::text[]) WITH ORDINALITY AS w(f, t, s, i)
	    CROSS JOIN LATERAL (
	        SELECT ts, seq, kind, station, page_station, em, who, client, raw FROM hmi_event h
	        WHERE h.line = $1 AND h.ts >= w.f AND h.ts <= w.t
	          AND (h.station = w.s OR h.page_station = w.s OR h.kind = 'ui.page')
	        ORDER BY h.ts, h.seq LIMIT $5) e
	    ORDER BY w.i, e.ts, e.seq`, line, from, to, st, per)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([][]hmievents.Event, len(spans))
	for rows.Next() {
		var i int64
		var e hmievents.Event
		var data []byte
		if err := rows.Scan(&i, &e.TS, &e.Kind, &e.Station, &e.PageStation, &e.EM, &e.Who, &e.Client, &data); err != nil {
			return nil, err
		}
		e.Data = data
		if i >= 1 && int(i) <= len(out) {
			out[i-1] = append(out[i-1], e)
		}
	}
	return out, rows.Err()
}

// HMIBoots implements hmievents.Store.
func (p *PG) HMIBoots(ctx context.Context, line string, from, to time.Time) ([]hmievents.Boot, error) {
	rows, err := p.pool.Query(ctx, `
	    SELECT boot, max(host), max(hmi), min(ts), max(ts), bool_or(kind = 'hmi.stop'), count(*)
	    FROM hmi_event WHERE line = $1 AND ts >= $2 AND ts <= $3
	    GROUP BY boot ORDER BY min(ts)`, line, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (hmievents.Boot, error) {
		var b hmievents.Boot
		err := r.Scan(&b.Boot, &b.Host, &b.HMI, &b.First, &b.Last, &b.Stopped, &b.Events)
		return b, err
	})
}

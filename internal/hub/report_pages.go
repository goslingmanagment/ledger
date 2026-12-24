package hub

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/goslingmanagment/ledger/internal/ledger"
)

// ReportPage is a row of v_report_pages: a page of a person's day, what the post and Hub's report say of it, and which
// of the two the day accrues from.
type ReportPage struct {
	Person, Date, Page, Model string
	Posted, Hub               sql.NullInt64 // micros
	HubState                  string        // "" — no report of Hub's for the day
	Basis                     string        // hub, post
	ReportID                  sql.NullInt64 // the agent's report behind a day of posts
}

// ReportPages is the whole view. SQLite works the view out in full for every query that names it, one person's days
// included, so a payout brief, which asks it about the person's days and about the lines of everybody's, reads it once.
type ReportPages []ReportPage

// ReadReportPages reads v_report_pages by date, model and page.
func ReadReportPages(ctx context.Context, q ledger.Querier) (ReportPages, error) {
	rows, err := q.QueryContext(ctx, `SELECT person, report_date, page, model, posted_micros, hub_micros, COALESCE(hub_state, ''), basis, report_id
		FROM v_report_pages ORDER BY report_date, model, page`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out ReportPages
	for rows.Next() {
		var p ReportPage
		if err := rows.Scan(&p.Person, &p.Date, &p.Page, &p.Model, &p.Posted, &p.Hub, &p.HubState, &p.Basis, &p.ReportID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// reportPagesParam is a table with the columns of v_report_pages that activePersonalLines joins, read from the parameter
// ReportPages.param makes.
const reportPagesParam = `(SELECT value->>0 AS person,value->>1 AS report_date,value->>2 AS page,value->>3 AS basis,value->>4 AS report_id FROM json_each(?))`

func (ps ReportPages) param() (string, error) {
	rows := make([][5]any, len(ps))
	for i, p := range ps {
		rows[i] = [5]any{p.Person, p.Date, p.Page, p.Basis, nil}
		if p.ReportID.Valid {
			rows[i][4] = p.ReportID.Int64
		}
	}
	raw, err := json.Marshal(rows)
	return string(raw), err
}

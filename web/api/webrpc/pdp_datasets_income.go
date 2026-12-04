package webrpc

import (
	"context"
	"time"

	"golang.org/x/xerrors"
)

type PDPDataSetIncome struct {
	RecordedIncome string `json:"recordedIncome,omitempty"`
	// Unset until PDPv0_Income has recorded the data set's rails.
	RecordedSince  *time.Time `json:"recordedSince,omitempty"`
	MissingPeriods int        `json:"missingPeriods"`
}

func (a *WebRPC) PDPDataSetIncome(ctx context.Context, id int64) (*PDPDataSetIncome, error) {
	if id <= 0 {
		return nil, xerrors.Errorf("invalid dataset id")
	}
	var rows []struct {
		StartedAt      time.Time `db:"started_at"`
		NetAmount      string    `db:"net_amount"`
		MissingPeriods int       `db:"missing_periods"`
	}
	err := a.Deps.DB.Select(ctx, &rows, `
		SELECT c.started_at,
		       (SELECT COALESCE(SUM(e.net_amount), 0)::TEXT
		        FROM pdp_income_events e
		        WHERE e.data_set = r.data_set) AS net_amount,
		       (SELECT COUNT(*)
		        FROM pdp_income_gaps g
		        WHERE g.recorded_at > r.created_at) AS missing_periods
		FROM pdp_data_set_rails r
		CROSS JOIN pdp_income_cursor c
		WHERE r.data_set = $1 AND c.started_at IS NOT NULL`, id)
	if err != nil {
		return nil, xerrors.Errorf("load income of dataset %d: %w", id, err)
	}
	if len(rows) == 0 {
		return &PDPDataSetIncome{}, nil
	}
	row := rows[0]
	net, err := parseSQLNumericInt(row.NetAmount)
	if err != nil {
		return nil, xerrors.Errorf("parse income of dataset %d: %w", id, err)
	}
	return &PDPDataSetIncome{
		RecordedIncome: formatUsdfc(net),
		RecordedSince:  &row.StartedAt,
		MissingPeriods: row.MissingPeriods,
	}, nil
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sq "github.com/Masterminds/squirrel"
)

const (
	// Rules waiting to be detected again live in the collection database. One
	// row is one detection request; the id gives the queue its order.
	applianceRulesDetectTable = "appliance_rules_detect"

	rulesDetectColID     = "id"
	rulesDetectColRuleID = "rule_id"
)

// ApplianceRulesDetectStore owns the queue of rules waiting for detection.
type ApplianceRulesDetectStore struct {
	db QueryInterceptor
}

func NewApplianceRulesDetectStore(db QueryInterceptor) *ApplianceRulesDetectStore {
	return &ApplianceRulesDetectStore{db: db}
}

// Push adds a rule to the detection queue.
func (s *ApplianceRulesDetectStore) Push(ctx context.Context, ruleID int64) error {
	query, args, err := sq.Insert(applianceRulesDetectTable).
		Columns(rulesDetectColRuleID).
		Values(ruleID).
		ToSql()
	if err != nil {
		return fmt.Errorf("building push appliance rule query: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("pushing appliance rule %d to detection queue: %w", ruleID, err)
	}

	return nil
}

// Pop removes and returns the next rule to detect. The second return value is
// false when the queue is empty.
func (s *ApplianceRulesDetectStore) Pop(ctx context.Context) (int64, bool, error) {
	firstIDQuery, firstIDArgs, err := sq.Select(rulesDetectColID).
		From(applianceRulesDetectTable).
		OrderBy(rulesDetectColID).
		Limit(1).
		ToSql()
	if err != nil {
		return 0, false, fmt.Errorf("building pop appliance rule query: %w", err)
	}

	query, args, err := sq.Delete(applianceRulesDetectTable).
		Where(sq.Expr(rulesDetectColID+" = ("+firstIDQuery+")", firstIDArgs...)).
		Suffix("RETURNING " + rulesDetectColRuleID).
		ToSql()
	if err != nil {
		return 0, false, fmt.Errorf("building pop appliance rule query: %w", err)
	}

	var ruleID int64
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&ruleID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}

		return 0, false, fmt.Errorf("popping appliance rule from detection queue: %w", err)
	}

	return ruleID, true, nil
}

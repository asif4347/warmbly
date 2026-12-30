package repository

// Datamart Warmup: lets broadcasts (datamart/go/broadcast) read a segment's
// members with the same SQL the rest of the app uses. Copied into
// internal/repository by datamart/rebrand.py; not part of Warmbly.

import (
	"context"

	"github.com/google/uuid"

	"github.com/warmbly/warmbly/internal/infrastructure/db"
	"github.com/warmbly/warmbly/internal/models"
)

// DatamartSegmentClause matches contacts (alias c) in any of the segments.
// The workspace is $1, and the returned args start with it.
func DatamartSegmentClause(ctx context.Context, database *db.DB, orgID uuid.UUID, segmentIDs []uuid.UUID) (string, []any, error) {
	args := []any{orgID}
	if len(segmentIDs) == 0 {
		return "FALSE", args, nil
	}
	values := make([]string, 0, len(segmentIDs))
	for _, id := range segmentIDs {
		values = append(values, id.String())
	}
	def := &segmentDef{Match: models.SegmentMatchAny, Conditions: []models.SegmentCondition{{Field: "segment", Operator: models.SegOpIn, Values: values}}}
	return compileSegment(ctx, database, orgID, def, args)
}

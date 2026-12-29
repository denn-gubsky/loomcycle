package sqlshared

import (
	"database/sql"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// DynamicAgentCreator reads who registered an agent (DefPromoterFromColumns).
// An unreadable record is "not recorded", which only an operator may change,
// not an error: every run of the agent reads this row.
func DynamicAgentCreator(subject, class sql.NullString) store.DefPromoter {
	p, err := DefPromoterFromColumns(subject.Valid, subject.String, class.Valid, class.String)
	if err != nil {
		return store.DefPromoter{}
	}
	return p
}

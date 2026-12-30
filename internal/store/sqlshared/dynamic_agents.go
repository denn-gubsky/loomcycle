package sqlshared

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// registrant is dynamic_agents.creator_subject: who registered the agent, and
// the created_at, in microseconds, of the registration it is of. A server from
// before the column replaces a registration and leaves the column as it was, so
// without the time the row would name whoever made the one before.
type registrant struct {
	authz.SubjectRef
	RegisteredAt int64 `json:"registered_at"`
}

// DynamicAgentCreatorArgs is the (creator_subject, creator_class) pair of the
// registration made at createdAt.
func DynamicAgentCreatorArgs(p store.DefPromoter, createdAt time.Time) (subject, class any, err error) {
	subject, class, err = DefPromoterArgs(p)
	if err != nil || p.Subject == nil || subject == nil {
		return subject, class, err
	}
	b, err := json.Marshal(registrant{*p.Subject, createdAt.UnixMicro()})
	if err != nil {
		return nil, nil, err
	}
	return string(b), class, nil
}

// DynamicAgentCreator reads the pair back for the row made at createdAt. A
// record of another registration, or one that cannot be read, is "not
// recorded", which only an operator may change, not an error: every run of the
// agent reads this row.
func DynamicAgentCreator(subject, class sql.NullString, createdAt time.Time) store.DefPromoter {
	p, err := DefPromoterFromColumns(subject.Valid, subject.String, class.Valid, class.String)
	if err != nil {
		return store.DefPromoter{}
	}
	if p.Subject != nil {
		var r registrant
		if json.Unmarshal([]byte(subject.String), &r) != nil || r.RegisteredAt != createdAt.UnixMicro() {
			return store.DefPromoter{}
		}
	}
	return p
}

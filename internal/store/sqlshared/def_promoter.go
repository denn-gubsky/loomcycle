package sqlshared

import (
	"encoding/json"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The promoter of a definition's active version (RFC HP §2, migration 0150)
// is two columns on agent_def_active, skill_def_active, hook_def_active and
// mcp_server_def_active, which both stores read and write through these
// helpers so they cannot drift:
//
//	promoter_class   NULL      — promoted before the record existed: unknown.
//	                 'operator' | 'member' — recorded.
//	promoter_subject ''        — recorded, and nobody was on the promote's ctx.
//	                 JSON      — the promoter's authz.SubjectRef.
//
// The class decides whether the promoter was recorded at all; the subject is
// read only beside a recorded class. teamdef_active keeps its subject in
// promoter_acl_owner (teamdef_promoter.go) and records only the class here.

// DefPromoterArgs is the (promoter_subject, promoter_class) pair a promote or
// a restore writes for p. An unrecorded p (no class) writes NULL to both, so
// it reads back unknown, never nobody. A class that names neither plane is an
// error: a pointer must not carry a holder the guard cannot read.
func DefPromoterArgs(p store.DefPromoter) (subject, class any, err error) {
	if !p.Recorded() {
		return nil, nil, nil
	}
	cls, err := DefPromoterClassArg(p.Class)
	if err != nil {
		return nil, nil, err
	}
	if p.Subject == nil {
		return "", cls, nil
	}
	b, err := json.Marshal(p.Subject)
	if err != nil {
		return nil, nil, fmt.Errorf("promoter_subject: %w", err)
	}
	return string(b), cls, nil
}

// DefPromoterClassArg is the promoter_class value for class: NULL for "" (not
// recorded), else the class itself when it is one of the two planes.
func DefPromoterClassArg(class string) (any, error) {
	switch class {
	case "":
		return nil, nil
	case store.DefPromoterOperator, store.DefPromoterMember:
		return class, nil
	}
	return nil, fmt.Errorf("promoter_class %q is neither %q nor %q", class, store.DefPromoterOperator, store.DefPromoterMember)
}

// DefPromoterFromColumns reads the pair back. An unreadable subject, or a
// class that names neither plane, is an error, never "nobody": the guard
// would read that as a name it may promote over.
func DefPromoterFromColumns(subjectValid bool, subject string, classValid bool, class string) (store.DefPromoter, error) {
	if !classValid {
		return store.DefPromoter{}, nil
	}
	if _, err := DefPromoterClassArg(class); err != nil || class == "" {
		return store.DefPromoter{}, fmt.Errorf("promoter_class %q is unreadable", class)
	}
	p := store.DefPromoter{Class: class}
	if subjectValid && subject != "" {
		var ref authz.SubjectRef
		if err := json.Unmarshal([]byte(subject), &ref); err != nil {
			return store.DefPromoter{}, fmt.Errorf("promoter_subject is unreadable: %w", err)
		}
		p.Subject = &ref
	}
	return p, nil
}

// SetTeamDefPromoterClass reads teamdef_active.promoter_class into p (a
// captured promoter; nil is left alone). NULL leaves Class "" — a pointer
// promoted before the class was recorded, whose holder is unknown.
func SetTeamDefPromoterClass(p *store.TeamDefPromoter, valid bool, col string) error {
	if p == nil || !valid {
		return nil
	}
	if _, err := DefPromoterClassArg(col); err != nil || col == "" {
		return fmt.Errorf("teamdef_active promoter_class %q is unreadable", col)
	}
	p.Class = col
	return nil
}

// TeamDefPromoterClassArg is the promoter_class value a restore writes for p:
// NULL with no capture or no class, so a restore cannot turn "unknown" into a
// recorded holder.
func TeamDefPromoterClassArg(p *store.TeamDefPromoter) (any, error) {
	if p == nil {
		return nil, nil
	}
	return DefPromoterClassArg(p.Class)
}

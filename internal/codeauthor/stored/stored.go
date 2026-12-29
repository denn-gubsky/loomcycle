// Package stored finds the definitions in force that hold code somebody other
// than an operator stored, or that nobody knows who stored (RFC JF 5.2). They
// keep running, so the operator needs to be told they exist.
package stored

import (
	"context"
	"encoding/json"

	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Def names one definition. Never its code: a report goes to a log.
type Def struct {
	TenantID string `json:"tenant_id"`
	Family   string `json:"family"` // agent | team | hook
	Name     string `json:"name"`
	Version  int    `json:"version"`
	DefID    string `json:"def_id"`
	// Author is who stored the code: tenant_operator, member, run, or
	// "unknown" for a version older than the record.
	Author string `json:"author"`
}

// AuthorUnknown is Def.Author for a version nobody recorded an author for.
const AuthorUnknown = "unknown"

// Report is what is stored.
type Report struct {
	// Total counts every definition in force that holds code.
	Total int `json:"total"`
	// Unvouched are those the operator did not store: a member's, a run's, one
	// of an unknown author, and a tenant operator's while only the operator of
	// the deployment may author.
	Unvouched []Def `json:"unvouched"`
}

// Reader is the store read a report needs.
type Reader interface {
	EachActiveCodeDef(ctx context.Context, fn func(store.ActiveCodeDef) error) error
}

// Read builds the report for the value in effect.
func Read(ctx context.Context, st Reader, value codeauthor.Value) (Report, error) {
	rep := Report{Unvouched: []Def{}}
	err := st.EachActiveCodeDef(ctx, func(d store.ActiveCodeDef) error {
		if !holdsCode(d.Family, d.Definition) {
			return nil
		}
		rep.Total++
		author := d.Author
		switch author {
		case store.CodeAuthorAdmin, store.CodeAuthorOperator:
			return nil
		case store.CodeAuthorTenantOperator:
			if value != codeauthor.Admin {
				return nil
			}
		case store.CodeAuthorMember, store.CodeAuthorRun:
		default:
			author = AuthorUnknown
		}
		rep.Unvouched = append(rep.Unvouched, Def{TenantID: d.TenantID, Family: d.Family, Name: d.Name,
			Version: d.Version, DefID: d.DefID, Author: author})
		return nil
	})
	if err != nil {
		return Report{}, err
	}
	return rep, nil
}

type agentCode struct {
	Code string `json:"code_body"`
}

// holdsCode reads where each family keeps code. A definition that does not
// decode cannot run, so it holds none.
func holdsCode(family string, def json.RawMessage) bool {
	switch family {
	case "agent":
		var a agentCode
		return json.Unmarshal(def, &a) == nil && a.Code != ""
	case "team":
		var t struct {
			Local struct {
				Agents map[string]agentCode `json:"agents"`
			} `json:"local"`
		}
		if json.Unmarshal(def, &t) != nil {
			return false
		}
		for _, a := range t.Local.Agents {
			if a.Code != "" {
				return true
			}
		}
	case "hook":
		var h struct {
			Body struct {
				Kind string `json:"kind"`
			} `json:"body"`
		}
		return json.Unmarshal(def, &h) == nil && h.Body.Kind == "code-js"
	}
	return false
}

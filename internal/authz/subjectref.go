package authz

import (
	"context"
	"errors"
)

// SubjectRef names the subject a set is compiled for, as a record that
// outlives the request keeps it: a trigger definition's owner (RFC EZ §1.5),
// whose set is compiled again each time the trigger fires. Ids and a class
// only — never a bearer, and not the compiled rules, so a binding changed
// after the definition was written holds at the next fire.
type SubjectRef struct {
	TenantID   string `json:"tenant_id"`
	Subject    string `json:"subject"`
	TokenDefID string `json:"token_def_id,omitempty"`
	// Class is the token class the set's baseline is chosen for
	// (aclres.ClassKey), as Subject.Class.
	Class string `json:"class"`
	// HeldTo is the other subjects whose sets bind too (Effective.HeldTo): a
	// webhook's author, for what a run that acts as its user (Subject) leaves
	// behind. Each set is compiled again beside Subject's. Empty for nearly
	// every record, and always for the entries themselves.
	HeldTo []SubjectRef `json:"held_to,omitempty"`
}

// Same reports whether r and o name one subject, token and class. HeldTo is
// not compared.
func (r SubjectRef) Same(o SubjectRef) bool {
	return r.TenantID == o.TenantID && r.Subject == o.Subject && r.TokenDefID == o.TokenDefID && r.Class == o.Class
}

// RefOf records s; nil when s names no subject.
func RefOf(s Subject) *SubjectRef {
	if s.ID == "" {
		return nil
	}
	return &SubjectRef{TenantID: s.TenantID, Subject: s.ID, TokenDefID: s.TokenDefID, Class: s.Class}
}

// Ref records whose set e is and whom it is held to, so what a run leaves
// behind is bound as the run was; nil when e names no subject.
func (e *Effective) Ref() *SubjectRef {
	if e == nil {
		return nil
	}
	ref := RefOf(e.Subject)
	if ref != nil {
		ref.HeldTo = e.HeldTo()
	}
	return ref
}

// ResolveHeld compiles subject's CURRENT set with resolve, held to that of
// each of heldTo. A set that cannot be read is an error, never one set fewer.
func ResolveHeld(ctx context.Context, resolve func(context.Context, Subject) (*Effective, error), subject Subject, heldTo []SubjectRef) (*Effective, error) {
	eff, err := resolve(ctx, subject)
	if err != nil {
		return nil, err
	}
	for _, h := range heldTo {
		ceiling, err := resolve(ctx, h.AsSubject())
		if err != nil {
			return nil, err
		}
		if eff == nil || ceiling == nil {
			return nil, errors.New("authz: a subject's access-control set could not be compiled")
		}
		eff = eff.Within(ceiling)
	}
	return eff, nil
}

// StrictestMode is the rollout mode of what tenant and the subjects heldTo
// bind together: the strictest of their tenants' modes.
func StrictestMode(modeOf func(tenant string) Mode, tenant string, heldTo []SubjectRef) Mode {
	mode := modeOf(tenant)
	for _, h := range heldTo {
		if m := modeOf(h.TenantID); m.Strictness() > mode.Strictness() {
			mode = m
		}
	}
	return mode
}

// AsSubject is the reference as the resolver reads it; Groups are recomputed
// when it is compiled.
func (r SubjectRef) AsSubject() Subject {
	return Subject{TenantID: r.TenantID, ID: r.Subject, TokenDefID: r.TokenDefID, Class: r.Class}
}

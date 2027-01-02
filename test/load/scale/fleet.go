package main

import "fmt"

// fleet is who uses the deployment under test: users numbered from 0, in
// tenants of very different sizes, since a shared queue is only fair if the
// smallest tenant does not wait for the largest. Tenant 0 has half the users,
// the last one has 0.5% of them, and the others share the rest evenly.
type fleet struct{ users, tenants int }

func (f fleet) check() error {
	if f.tenants < 1 || f.users < 2*f.tenants {
		return fmt.Errorf("needs at least one tenant, and two users for each: %d users in %d tenants", f.users, f.tenants)
	}
	return nil
}

func userName(n int) string { return fmt.Sprintf("load-user-%d", n) }

func tenantName(t int) string { return fmt.Sprintf("load-t%02d", t) }

// tenantOf returns the tenant of user n.
func (f fleet) tenantOf(n int) int {
	if f.tenants == 1 {
		return 0
	}
	half, last := f.users/2, f.users-f.smallest()
	switch {
	case n < half:
		return 0
	case n >= last:
		return f.tenants - 1
	default:
		return 1 + (n-half)*(f.tenants-2)/(last-half)
	}
}

func (f fleet) smallest() int { return max(f.users/200, 1) }

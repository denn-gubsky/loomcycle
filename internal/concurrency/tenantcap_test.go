package concurrency

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// cluster is a tenantGate for several semaphores, as the database is for
// several replicas.
type cluster struct {
	mu   sync.Mutex
	rows map[string]map[string]clusterRow // tenant, replica
	down bool
	// most is the highest sum a TryAdmit ever let through.
	most map[string]int
}

type clusterRow struct {
	n       int
	waiting bool
}

type clusterReplica struct {
	c  *cluster
	id string
}

var errDown = errors.New("database down")

func (r clusterReplica) TryAdmit(_ context.Context, tenant string, own, cap int, more, waits bool) (bool, bool, error) {
	time.Sleep(time.Duration(rand.N(1000)) * time.Microsecond)
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	if r.c.down {
		return false, false, errDown
	}
	sum, others := own+1, false
	for id, row := range r.c.rows[tenant] {
		if id != r.id {
			sum += row.n
			others = others || row.waiting
		}
	}
	if sum > cap {
		r.put(tenant, clusterRow{own, waits})
		return false, others, nil
	}
	r.put(tenant, clusterRow{own + 1, more})
	r.c.most[tenant] = max(r.c.most[tenant], sum)
	return true, others, nil
}

func (r clusterReplica) Set(_ context.Context, tenant string, own int, waiting bool) error {
	time.Sleep(time.Duration(rand.N(1000)) * time.Microsecond)
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	if r.c.down {
		return errDown
	}
	r.put(tenant, clusterRow{own, waiting})
	return nil
}

func (r clusterReplica) put(tenant string, row clusterRow) {
	if r.c.rows[tenant] == nil {
		r.c.rows[tenant] = map[string]clusterRow{}
	}
	if row == (clusterRow{}) {
		delete(r.c.rows[tenant], r.id)
		return
	}
	r.c.rows[tenant][r.id] = row
}

func newCluster() *cluster {
	return &cluster{rows: map[string]map[string]clusterRow{}, most: map[string]int{}}
}

func (c *cluster) replica(id string, slots, queue, cap int) *Semaphore {
	return New(slots, queue, 0).WithTenantGate(clusterReplica{c, id}).WithTenantCap(cap)
}

func mustAdmit(t *testing.T, s *Semaphore, tenant, user string, slot *RunSlot) func() {
	t.Helper()
	release, err := s.Admit(t.Context(), AdmitRequest{TenantID: tenant, UserID: user, Slot: slot, Reject: true})
	if err != nil {
		t.Fatalf("admit a run of %s/%s: %v", tenant, user, err)
	}
	return release
}

// tenantIdle fails when the semaphore still holds anything after every run.
func tenantIdle(t *testing.T, s *Semaphore) {
	t.Helper()
	synctest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active != 0 || s.queued != 0 || s.lent != 0 || s.parked != 0 || s.woken != 0 || len(s.tenants) != 0 {
		t.Errorf("after every run ended: active=%d queued=%d lent=%d parked=%d woken=%d tenants=%d, want all 0",
			s.active, s.queued, s.lent, s.parked, s.woken, len(s.tenants))
	}
}

func TestTenantCap_ARunOverItWaitsAndOtherTenantsDoNot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(10, 10, 0).WithTenantCap(2)
		first, second := mustAdmit(t, s, "a", "u1", nil), mustAdmit(t, s, "a", "u2", nil)

		_, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a", UserID: "u3", Reject: true})
		var full *ErrTenantQuotaExhausted
		if !errors.As(err, &full) || full.Cap != 2 || full.TenantID != "a" {
			t.Fatalf("a third run that will not wait: %v", err)
		}

		var info QueueInfo
		started := make(chan func(), 1)
		go func() {
			// No user: it counts against its tenant all the same.
			r, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a", Ticket: "w", OnQueued: func(i QueueInfo) error { info = i; return nil }})
			if err != nil {
				t.Errorf("the waiting run: %v", err)
			}
			started <- r
		}()
		synctest.Wait()
		if info != (QueueInfo{Reason: QueueReasonTenantCap, Position: 1}) {
			t.Fatalf("reported %+v", info)
		}
		if at, ok := s.Position("w"); !ok || at != info {
			t.Fatalf("Position = %+v %v", at, ok)
		}
		other := mustAdmit(t, s, "b", "u1", nil)
		first()
		third := <-started
		second()
		third()
		other()
		tenantIdle(t, s)
	})
}

// Runs waiting on the cap go on in their users' turns, and may take only half
// of the queue, so the tenant cannot turn other tenants' runs away.
func TestTenantCap_TheWaitIsFairAndTakesHalfTheQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(10, 8, 0).WithTenantCap(1)
		release := mustAdmit(t, s, "a", "u", nil)
		order := make(chan string, 4)
		for _, user := range []string{"busy", "busy", "busy", "late"} {
			go func() {
				r, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a", UserID: user})
				if err != nil {
					t.Error(err)
					return
				}
				order <- user
				r()
			}()
			synctest.Wait()
		}
		_, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a", UserID: "x"})
		if c, n, ok := QueueBound(err); !IsTenantQuotaExhausted(err) || !ok || c != 4 || n != 4 {
			t.Fatalf("the fifth waiting run: %v", err)
		}
		mustAdmit(t, s, "b", "u", nil)()
		release()
		synctest.Wait()
		if a, b := <-order, <-order; a != "busy" || b != "late" {
			t.Errorf("went on in the order %s, %s, want busy, late", a, b)
		}
		<-order
		<-order
		tenantIdle(t, s)
	})
}

// An idle chat does not count; woken it is counted again and not refused.
func TestTenantCap_AChatCountsOnlyWhileItWorks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(1, 10, 0).WithTenantCap(1)
		chat := &RunSlot{}
		endChat := mustAdmit(t, s, "a", "u", chat)
		if !chat.LendParked() {
			t.Fatal("the chat did not lend its slot")
		}
		endRun := mustAdmit(t, s, "a", "u", nil)
		woken := make(chan error, 1)
		go func() { woken <- chat.Reclaim(t.Context()) }()
		synctest.Wait()
		if st := s.Stats(); len(st.Tenants) != 1 || st.Tenants[0].Held != 2 {
			t.Fatalf("with the chat woken: %+v, want 2 held", st.Tenants)
		}
		// One that stops waiting for its slot is idle again.
		ctx, cancel := context.WithCancel(t.Context())
		other := &RunSlot{}
		s.SetCaps(3, 10)
		<-woken
		s.WithTenantCap(3)
		endOther := mustAdmit(t, s, "a", "u", other)
		other.LendParked()
		s.SetCaps(1, 10)
		gone := make(chan error, 1)
		go func() { gone <- other.Reclaim(ctx) }()
		synctest.Wait()
		cancel()
		<-gone
		if st := s.Stats(); st.Tenants[0].Held != 2 {
			t.Fatalf("after the second chat gave up: %+v, want 2 held", st.Tenants)
		}
		endRun()
		endOther()
		endChat()
		tenantIdle(t, s)
	})
}

func TestTenantCap_AReloadAppliesToRunsAlreadyThere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(10, 10, 0)
		ends := []func(){mustAdmit(t, s, "a", "u", nil), mustAdmit(t, s, "a", "u", nil)}
		s.WithTenantCap(2) // both were counted before there was a cap
		if _, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a", Reject: true}); !IsTenantQuotaExhausted(err) {
			t.Fatalf("a third run = %v", err)
		}
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				r, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a"})
				if err != nil {
					t.Error(err)
					return
				}
				r()
			})
		}
		synctest.Wait()
		s.WithTenantCap(0)
		wg.Wait()
		for _, end := range ends {
			end()
		}
		tenantIdle(t, s)
	})
}

// Runs started, parked, woken and cancelled at random on three replicas: new
// runs never pass the cap while nothing wakes, all runs get their turn, and
// nothing is left counted.
func TestTenantCap_HoldsOverReplicas(t *testing.T) {
	for _, parks := range []bool{false, true} {
		t.Run(fmt.Sprintf("parks=%v", parks), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const cap = 4
				c := newCluster()
				var mu sync.Mutex
				working, most, ran := 0, 0, 0
				work := func(d int) {
					mu.Lock()
					defer mu.Unlock()
					working += d
					most = max(most, working)
				}
				var wg sync.WaitGroup
				var sems []*Semaphore
				for i := range 3 {
					s := c.replica(fmt.Sprint("r", i), 8, 400, cap)
					sems = append(sems, s)
					for n := range 60 {
						wg.Go(func() {
							time.Sleep(time.Duration(rand.N(5000)) * time.Millisecond)
							ctx, cancel := context.WithCancel(t.Context())
							defer cancel()
							if n%10 == 0 {
								time.AfterFunc(time.Duration(rand.N(3000))*time.Millisecond, cancel)
							}
							slot := &RunSlot{}
							end, err := s.Admit(ctx, AdmitRequest{TenantID: "a", UserID: fmt.Sprint(n % 7), Slot: slot})
							if err != nil {
								if ctx.Err() == nil {
									t.Errorf("refused: %v", err)
								}
								return
							}
							work(1)
							time.Sleep(time.Duration(rand.N(300)) * time.Millisecond)
							work(-1)
							if parks && slot.LendParked() {
								time.Sleep(time.Duration(rand.N(300)) * time.Millisecond)
								if slot.Reclaim(ctx) == nil {
									time.Sleep(time.Duration(rand.N(300)) * time.Millisecond)
								}
							}
							end()
							mu.Lock()
							ran++
							mu.Unlock()
						})
					}
				}
				wg.Wait()
				if c.most["a"] > cap {
					t.Errorf("a run was admitted as number %d over a cap of %d", c.most["a"], cap)
				}
				if !parks && most > cap {
					t.Errorf("%d runs worked at once, cap %d", most, cap)
				}
				if ran < 150 {
					t.Errorf("%d runs ran", ran)
				}
				time.Sleep(10 * time.Second)
				for _, s := range sems {
					tenantIdle(t, s)
				}
				if len(c.rows["a"]) != 0 {
					t.Errorf("rows left: %v", c.rows["a"])
				}
			})
		})
	}
}

// A replica with a backlog takes a slot it freed only after a poll, so another
// replica's waiting runs are not starved by it.
func TestTenantCap_ABusyReplicaDoesNotStarveAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCluster()
		busy, quiet := c.replica("busy", 8, 2000, 2), c.replica("quiet", 8, 2000, 2)
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		run := func(s *Semaphore, done func()) {
			wg.Go(func() {
				end, err := s.Admit(ctx, AdmitRequest{TenantID: "a"})
				if err != nil {
					return
				}
				time.Sleep(200 * time.Millisecond)
				end()
				if done != nil {
					done()
				}
			})
		}
		for range 500 {
			run(busy, nil)
		}
		time.Sleep(5 * time.Second)
		start, took := time.Now(), make(chan time.Duration, 10)
		for range 10 {
			run(quiet, func() { took <- time.Since(start) })
		}
		var last time.Duration
		for range 10 {
			last = <-took
		}
		if last > 60*time.Second {
			t.Errorf("the quiet replica's 10 runs took %v beside a backlog of 500", last)
		}
		cancel()
		wg.Wait()
		time.Sleep(10 * time.Second)
		tenantIdle(t, busy)
		tenantIdle(t, quiet)
	})
}

// With the shared count unreachable a new run is refused with the reason, one
// that waits goes on waiting, and the count is right once it is back.
func TestTenantCap_TheSharedCountGoesAwayAndComesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCluster()
		s := c.replica("r", 8, 10, 1)
		end := mustAdmit(t, s, "a", "u", nil)
		got := make(chan func(), 1)
		go func() {
			r, err := s.Admit(t.Context(), AdmitRequest{TenantID: "a"})
			if err != nil {
				t.Errorf("the waiting run: %v", err)
			}
			got <- r
		}()
		time.Sleep(time.Second)
		c.mu.Lock()
		c.down = true
		c.mu.Unlock()
		if _, err := s.Admit(t.Context(), AdmitRequest{TenantID: "b"}); !errors.Is(err, errDown) {
			t.Errorf("a new run with the count away = %v", err)
		}
		end()
		time.Sleep(20 * time.Second)
		select {
		case <-got:
			t.Fatal("a run went on uncounted")
		default:
		}
		c.mu.Lock()
		c.down = false
		c.mu.Unlock()
		(<-got)()
		time.Sleep(10 * time.Second)
		tenantIdle(t, s)
		if len(c.rows["a"])+len(c.rows["b"]) != 0 {
			t.Errorf("rows left: %v", c.rows)
		}
	})
}

// A living replica whose rows were deleted as a dead one's writes them again.
func TestTenantCap_ASyncRestoresDeletedRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCluster()
		s := c.replica("r", 8, 10, 2)
		end := mustAdmit(t, s, "a", "u", nil)
		ctx, cancel := context.WithCancel(t.Context())
		go s.RunTenantSync(ctx, 30*time.Second)
		c.mu.Lock()
		delete(c.rows, "a")
		c.mu.Unlock()
		time.Sleep(31 * time.Second)
		c.mu.Lock()
		if got := c.rows["a"]["r"].n; got != 1 {
			t.Errorf("the row says %d, want 1", got)
		}
		c.mu.Unlock()
		end()
		cancel()
		time.Sleep(time.Second)
		tenantIdle(t, s)
	})
}

// A resumed run is counted and never held back.
func TestTenantCap_AResumedRunIsCountedNotRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(1, 10, 0).WithTenantCap(1)
		end := mustAdmit(t, s, "a", "u", nil)
		ctx, cancel := context.WithCancel(t.Context())
		failed := make(chan error, 1)
		go func() { _, _, _, err := s.WaitForUser(ctx, "a", "u", nil, nil); failed <- err }()
		synctest.Wait()
		if got := s.Stats().Tenants[0].Held; got != 2 {
			t.Errorf("held = %d, want 2", got)
		}
		cancel()
		<-failed
		end()
		tenantIdle(t, s)
	})
}

// A run that waited on the tenant's cap is not refused afterwards because its
// user holds many places in the queue for a slot, and its place is given back.
func TestTenantCap_ARunThatWaitedIsNotRefusedInTheSlotQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(1, 10, 0).WithTenantCap(2).WithQueuedPerUserCap(1)
		end := mustAdmit(t, s, "b", "other", nil)
		ctx, cancel := context.WithCancel(t.Context())
		results := make(chan error, 3)
		for i := range 3 { // two wait for the slot, one on the cap
			go func() {
				r, err := s.Admit(ctx, AdmitRequest{TenantID: "a", UserID: []string{"u", "v", "u"}[i]})
				if err == nil {
					r()
				}
				results <- err
			}()
			synctest.Wait()
		}
		s.WithTenantCap(3) // the third moves on, behind its user's first
		synctest.Wait()
		select {
		case err := <-results:
			t.Errorf("a waiting run ended early: %v", err)
		default:
		}
		end()
		for range 3 {
			if err := <-results; err != nil {
				t.Errorf("a run that waited was refused: %v", err)
			}
		}
		cancel()
		tenantIdle(t, s)
	})
}

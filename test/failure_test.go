//go:build e2e

package test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

type row struct {
	provider, status string
	input, output    int64
	cost             int64
	estimated        bool
}

func (s *system) ledger(user string) map[string]row {
	s.t.Helper()
	rows, err := s.db.Query(context.Background(), `SELECT request_id, provider, status, input_tokens, output_tokens, cost_nanos, estimated
		FROM usage JOIN users u ON u.id = user_id WHERE u.name = $1`, user)
	if err != nil {
		s.t.Fatal(err)
	}
	defer rows.Close()
	all := map[string]row{}
	for rows.Next() {
		var id string
		var r row
		if err := rows.Scan(&id, &r.provider, &r.status, &r.input, &r.output, &r.cost, &r.estimated); err != nil {
			s.t.Fatal(err)
		}
		all[id] = r
	}
	return all
}

// settled waits until no reservation is left, then compares Redis with the ledger.
func (s *system) settled(user string) map[string]row {
	s.t.Helper()
	ctx := context.Background()
	s.eventually("all reservations to be settled", 40*time.Second, func() bool {
		n, err := s.redis.ZCard(ctx, "setu:reservations").Result()
		return err == nil && n == 0
	})
	ledger := s.ledger(user)
	var id, total int64
	for _, r := range ledger {
		total += r.cost
	}
	if err := s.db.QueryRow(ctx, "SELECT id FROM users WHERE name = $1", user).Scan(&id); err != nil {
		s.t.Fatal(err)
	}
	prefix := fmt.Sprintf("setu:%d:%s:", id, time.Now().UTC().Format("2006-01"))
	spent, _ := s.redis.Get(ctx, prefix+"spent").Int64()
	held, _ := s.redis.Get(ctx, prefix+"held").Int64()
	if spent != total || held != 0 {
		s.t.Errorf("%s: the ledger has %d, Redis has %d spent and %d held", user, total, spent, held)
	}
	return ledger
}

var prices = map[string][2]int64{"first": {1000, 2000}, "second": {3000, 4000}}

// check compares what the clients saw with the ledger, request by request.
func check(t *testing.T, results []result, ledger map[string]row) (complete, cut, refused int) {
	t.Helper()
	for _, r := range results {
		entry, found := ledger[r.id]
		switch {
		case r.complete:
			complete++
			p := prices[r.provider]
			want := row{r.provider, "ok", r.input, r.output, r.input*p[0] + r.output*p[1], false}
			if entry != want {
				t.Errorf("request %s: the ledger has %+v, the client got %+v", r.id, entry, want)
			}
		case r.code == 200:
			cut++
			if r.problem == "" && entry.status != "lost" || !found {
				t.Errorf("request %s was cut off without an error: %+v %+v", r.id, r, entry)
			}
		default:
			refused++
			if entry.cost != 0 && entry.status != "lost" {
				t.Errorf("request %s was refused but cost money: %+v", r.id, entry)
			}
		}
	}
	return
}

func TestFailures(t *testing.T) {
	s := start(t)
	key := func(user, dollars string) string {
		return s.run(s.bin, "keys", "create", "-user", user, "-budget", dollars)
	}

	t.Run("200 requests at once can't overspend", func(t *testing.T) {
		s.t = t
		const budget = 5_000_000 // nanodollars, about 6 reservations
		small := key("small", "0.005")
		results := make([]result, 200)
		var wg sync.WaitGroup
		for i := range results {
			wg.Go(func() { results[i] = chat(s.address[i%2], small, i%4 < 2, 100) })
		}
		wg.Wait()
		complete, cut, refused := check(t, results, s.settled("small"))
		var total int64
		for _, r := range s.ledger("small") {
			total += r.cost
		}
		if total > budget || complete == 0 || refused == 0 || cut != 0 {
			t.Errorf("spent %d of %d with %d complete, %d cut, %d refused", total, budget, complete, cut, refused)
		}
		for _, r := range results {
			if !r.complete && r.code != 402 {
				t.Errorf("want 402, got %+v", r)
			}
		}
		t.Logf("%d answered, %d refused, spent $%.6f of $%.6f", complete, refused, float64(total)/1e9, budget/1e9)
	})

	user := key("busy", "1000")
	var all []result
	phase := func(name string, during func(), verify func(t *testing.T, results []result)) {
		t.Run(name, func(t *testing.T) {
			s.t = t
			s.ready()
			stop := s.traffic(user, 30)
			time.Sleep(time.Second)
			during()
			time.Sleep(time.Second)
			results := stop()
			all = append(all, results...)
			verify(t, results)
		})
	}
	// Streams that were open when a provider died can't be saved. Everything else must succeed.
	onlyOpenStreamsCut := func(t *testing.T, results []result) {
		cut := 0
		for _, r := range results {
			if r.code != 200 {
				t.Errorf("request failed: %+v", r)
			} else if !r.complete {
				cut++
			}
		}
		if cut > 30 {
			t.Errorf("%d streams were cut, but only 30 clients were connected", cut)
		}
		t.Logf("%d requests, %d open streams cut with an error", len(results), cut)
	}
	recovers := func(t *testing.T, results []result) {
		if last := results[len(results)-1]; !last.complete {
			t.Errorf("no recovery: %+v", last)
		}
		complete := 0
		for _, r := range results {
			if r.complete {
				complete++
			} else if r.code != 503 && r.code != 200 {
				t.Errorf("want a clear 503, got %+v", r)
			}
		}
		t.Logf("%d requests, %d complete, the others refused", len(results), complete)
	}

	phase("a provider dies", func() {
		s.first.down.Store(true)
		time.Sleep(2 * time.Second)
	}, func(t *testing.T, results []result) {
		onlyOpenStreamsCut(t, results)
		if !slices.ContainsFunc(results, func(r result) bool { return r.provider == "first" }) ||
			!slices.ContainsFunc(results, func(r result) bool { return r.provider == "second" }) {
			t.Error("both providers must have answered")
		}
	})
	s.first.down.Store(false)

	phase("PostgreSQL dies", func() {
		s.run("docker", "kill", s.names["postgres"])
		time.Sleep(3 * time.Second)
		s.run("docker", "start", s.names["postgres"])
	}, onlyOpenStreamsCut)

	for _, name := range []string{"nats", "redis"} {
		phase(name+" dies", func() {
			s.run("docker", "kill", s.names[name])
			time.Sleep(2 * time.Second)
			s.run("docker", "start", s.names[name])
			s.ready()
		}, recovers)
	}

	phase("a gateway dies", func() {
		s.gateways[0].Process.Kill()
		s.gateways[0].Wait()
		time.Sleep(time.Second)
		s.startGateway(0)
		s.ready()
	}, func(t *testing.T, results []result) {})

	t.Run("every request is in the ledger once, with the right cost", func(t *testing.T) {
		s.t = t
		s.eventually("PostgreSQL", 20*time.Second, func() bool { return s.db.Ping(context.Background()) == nil })
		ledger := s.settled("busy")
		complete, cut, refused := check(t, all, ledger)
		count := map[string]int{}
		for _, r := range ledger {
			count[r.status]++
		}
		if count["lost"] == 0 || count["lost"] > 30 {
			t.Errorf("the killed gateway had up to 30 open requests, but %d are marked as lost", count["lost"])
		}
		if count["ok"] < complete {
			t.Errorf("%d complete replies, %d in the ledger", complete, count["ok"])
		}
		t.Logf("clients: %d complete, %d cut, %d refused. Ledger: %v", complete, cut, refused, count)
	})
}

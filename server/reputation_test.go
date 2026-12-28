package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"adassay.com/internal/core"
)

func reputation(t *testing.T, st *Store, clientID string) (upheld, refuted int) {
	t.Helper()
	in, err := loadInstall(st.conn(), clientID)
	if err != nil {
		t.Fatalf("reputation of %s: %v", clientID, err)
	}
	return in.upheld, in.refuted
}

func setAge(t *testing.T, st *Store, clientID string, age time.Duration) {
	t.Helper()
	if _, err := st.conn().Exec(`UPDATE installs SET created = ? WHERE client_id = ?`, time.Now().Add(-age).Unix(), clientID); err != nil {
		t.Fatalf("age %s: %v", clientID, err)
	}
}

func TestSidingWithAQuorumUpholdsTheInstall(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 2
	mux := testMux(st)
	hash := strings.Repeat("d", 64)
	drop := core.SubmitEntry{Hash: hash, Verdict: core.Drop, Source: core.SourceRules}

	for _, c := range []int{1, 2, 3} {
		if code := submitAs(t, mux, client(c), "", "", drop); code != http.StatusOK {
			t.Fatalf("client %d: status = %d", c, code)
		}
	}
	for _, c := range []int{1, 2} {
		if up, _ := reputation(t, st, client(c)); up != 0 {
			t.Errorf("client %d upheld = %d, want 0: it built the quorum rather than confirmed it", c, up)
		}
	}
	if up, _ := reputation(t, st, client(3)); up != 1 {
		t.Errorf("client 3 upheld = %d, want 1 for agreeing with a verdict already at quorum", up)
	}

	submitAs(t, mux, client(3), "", "", drop)
	if up, _ := reputation(t, st, client(3)); up != 1 {
		t.Errorf("client 3 upheld = %d after resubmitting, want 1: one hash earns once", up)
	}
}

func TestOverturnedVerdictRefutesItsBackers(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 2
	mux := testMux(st)
	hash := strings.Repeat("e", 64)
	drop := core.SubmitEntry{Hash: hash, Verdict: core.Drop, Source: core.SourceRules}
	keep := core.SubmitEntry{Hash: hash, Verdict: core.Keep, Source: core.SourceRules}

	submitAs(t, mux, client(1), "", "", drop)
	submitAs(t, mux, client(2), "", "", drop)
	submitAs(t, mux, client(3), "", "", keep)
	for _, c := range []int{1, 2} {
		if _, ref := reputation(t, st, client(c)); ref != 0 {
			t.Errorf("client %d refuted = %d before the challenger had a quorum", c, ref)
		}
	}
	submitAs(t, mux, client(4), "", "", keep)
	if got := stored(t, st, hash); got.Verdict != core.Keep {
		t.Fatalf("verdict = %v, want the challengers' keep at quorum", got.Verdict)
	}
	for _, c := range []int{1, 2} {
		if _, ref := reputation(t, st, client(c)); ref != 1 {
			t.Errorf("client %d refuted = %d, want 1 once its verdict was overturned", c, ref)
		}
	}
	for _, c := range []int{3, 4} {
		if _, ref := reputation(t, st, client(c)); ref != 0 {
			t.Errorf("client %d refuted = %d, want 0 for the side that won", c, ref)
		}
	}

	// Give both camps enough weight to keep flipping the row; a confirmation
	// still counts against its install only once.
	for _, c := range []int{1, 2, 3, 4} {
		if _, err := st.conn().Exec(`UPDATE installs SET upheld = ? WHERE client_id = ?`, installMaxWeit, client(c)); err != nil {
			t.Fatalf("upheld: %v", err)
		}
	}
	submitAs(t, mux, client(1), "", "", drop)
	submitAs(t, mux, client(3), "", "", keep)
	submitAs(t, mux, client(1), "", "", drop)
	if got := stored(t, st, hash); got.Verdict != core.Drop {
		t.Fatalf("verdict = %v, want the row to have flipped again", got.Verdict)
	}
	for _, c := range []int{1, 2, 3, 4} {
		if _, ref := reputation(t, st, client(c)); ref != 1 {
			t.Errorf("client %d refuted = %d after three flips, want 1: one confirmation, one refutation", c, ref)
		}
	}
}

func TestRefusedSubmitCostsNothing(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 1
	mux := testMux(st)
	hash := strings.Repeat("f", 64)

	voteAs(t, mux, client(1), hash, core.Drop)
	keep := core.SubmitEntry{Hash: hash, Verdict: core.Keep, Source: core.SourceRules}
	for range 2 {
		submitAs(t, mux, client(2), "", "", keep)
	}
	if got := stored(t, st, hash); got.Verdict != core.Drop {
		t.Fatalf("verdict = %v, want the human drop to stand", got.Verdict)
	}
	for _, c := range []int{1, 2} {
		if _, ref := reputation(t, st, client(c)); ref != 0 {
			t.Errorf("client %d refuted = %d, want 0: losing on rank proves nobody wrong", c, ref)
		}
	}
	if n, err := backers(st.conn(), st.d.clampSum, hash, core.NormVersion, core.Keep.String()); err != nil || n != 1 {
		t.Errorf("keep backers = %d (%v), want the refused submit saved with its weight", n, err)
	}
}

func setConfirmationAge(t *testing.T, st *Store, clientID string, age time.Duration) {
	t.Helper()
	if _, err := st.conn().Exec(`UPDATE confirmations SET created = ? WHERE client_id = ?`, time.Now().Add(-age).Unix(), clientID); err != nil {
		t.Fatalf("age confirmations of %s: %v", clientID, err)
	}
}

func TestRefutationExpires(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 1
	mux := testMux(st)
	lost, backed := strings.Repeat("a", 64), strings.Repeat("b", 64)

	submitAs(t, mux, client(1), "", "", core.SubmitEntry{Hash: lost, Verdict: core.Drop, Source: core.SourceRules})
	voteAs(t, mux, client(2), lost, core.Keep)
	submitAs(t, mux, client(1), "", "", core.SubmitEntry{Hash: backed, Verdict: core.Drop, Source: core.SourceRules})

	check := func(when string, refuted, weight int) {
		t.Helper()
		if _, ref := reputation(t, st, client(1)); ref != refuted {
			t.Errorf("%s: refuted = %d, want %d", when, ref, refuted)
		}
		if n, err := backers(st.conn(), st.d.clampSum, backed, core.NormVersion, core.Drop.String()); err != nil || n != weight {
			t.Errorf("%s: weight = %d (%v), want %d", when, n, err, weight)
		}
		if got := published(t, st, backed); got != (weight > 0) {
			t.Errorf("%s: published = %v, want %v", when, got, weight > 0)
		}
		if pub, _, err := st.countVerdicts(); err != nil || pub != 1+weight {
			t.Errorf("%s: published count = %d (%v), want %d", when, pub, err, 1+weight)
		}
	}
	check("fresh refutation", 1, 0)
	setConfirmationAge(t, st, client(1), refutedTTL-time.Hour)
	check("an hour before the expiry", 1, 0)
	setConfirmationAge(t, st, client(1), refutedTTL+time.Hour)
	check("an hour after the expiry", 0, 1)
}

func TestResubmittingDoesNotMoveARefutation(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 1
	mux := testMux(st)
	hash := strings.Repeat("c", 64)
	drop := core.SubmitEntry{Hash: hash, Verdict: core.Drop, Source: core.SourceRules}

	submitAs(t, mux, client(1), "", "", drop)
	voteAs(t, mux, client(2), hash, core.Keep)

	setConfirmationAge(t, st, client(1), refutedTTL-time.Hour)
	submitAs(t, mux, client(1), "", "", drop)
	var created int64
	if err := st.conn().QueryRow(`SELECT created FROM confirmations WHERE client_id = ?`, client(1)).Scan(&created); err != nil {
		t.Fatalf("created: %v", err)
	}
	if age := time.Since(time.Unix(created, 0)); age < refutedTTL-2*time.Hour {
		t.Errorf("confirmation age = %v, want it kept: a resubmit must not restart the penalty", age)
	}
	if _, ref := reputation(t, st, client(1)); ref != 1 {
		t.Errorf("refuted = %d, want 1: a resubmit must not clear a live penalty", ref)
	}

	setConfirmationAge(t, st, client(1), refutedTTL+time.Hour)
	submitAs(t, mux, client(1), "", "", drop)
	if _, ref := reputation(t, st, client(1)); ref != 0 {
		t.Errorf("refuted = %d, want 0: a resubmit must not revive an expired penalty", ref)
	}

	if err := refute(st.conn(), hash, core.NormVersion, core.Drop.String()); err != nil {
		t.Fatalf("refute: %v", err)
	}
	if _, ref := reputation(t, st, client(1)); ref != 1 {
		t.Errorf("refuted = %d, want 1: a renewed confirmation can lose again", ref)
	}
}

func TestOverturnSkipsSeeders(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 1
	mux := testMux(st)
	hash := strings.Repeat("d", 64)
	markSeeder(t, st, testClient)

	submit(t, st, core.SubmitEntry{Hash: hash, Verdict: core.Drop, Reasons: []string{"disclaimer"}, Source: core.SourceSeed})
	submitAs(t, mux, client(1), "", "", core.SubmitEntry{Hash: hash, Verdict: core.Drop, Source: core.SourceRules})
	voteAs(t, mux, client(2), hash, core.Keep)
	if got := stored(t, st, hash); got.Verdict != core.Keep {
		t.Fatalf("verdict = %v, want the vote to overturn the seeded drop", got.Verdict)
	}
	if _, ref := reputation(t, st, testClient); ref != 0 {
		t.Errorf("seeder refuted = %d, want 0", ref)
	}
	if _, ref := reputation(t, st, client(1)); ref != 1 {
		t.Errorf("client 1 refuted = %d, want 1: only seeders are exempt", ref)
	}

	// The weight ignores the marks of a current seeder, so only a revoked one
	// shows whether the overturn marked it.
	if err := st.markSeeders([]string{client(1)}); err != nil {
		t.Fatalf("markSeeders: %v", err)
	}
	if _, ref := reputation(t, st, testClient); ref != 0 {
		t.Errorf("revoked seeder refuted = %d, want 0: the overturn must not have marked it", ref)
	}
	if _, ref := reputation(t, st, client(1)); ref != 0 {
		t.Errorf("client 1 refuted = %d, want 0: a mark from before it became a seeder must not count", ref)
	}
	if n, err := backers(st.conn(), st.d.clampSum, hash, core.NormVersion, core.Drop.String()); err != nil || n != 3 {
		t.Errorf("drop backers = %d (%v), want 1 for the revoked seeder and 2 for client 1, upheld once", n, err)
	}
}

func TestRefusedSubmitsCountOnceTheQuorumIsLost(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 3
	mux := testMux(st)
	hash, elsewhere := strings.Repeat("8", 64), strings.Repeat("7", 64)
	drop := core.SubmitEntry{Hash: hash, Verdict: core.Drop, Source: core.SourceRules}

	for _, c := range []int{1, 2, 3} {
		voteAs(t, mux, client(c), hash, core.Keep)
	}
	for _, c := range []int{4, 5, 6} {
		submitAs(t, mux, client(c), "", "", drop)
	}
	if got := stored(t, st, hash); got.Verdict != core.Keep {
		t.Fatalf("verdict = %v, want keep while three humans stand behind it", got.Verdict)
	}

	if err := confirm(st.conn(), elsewhere, core.NormVersion, client(1), core.Drop.String(), core.SourceRules); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if err := refute(st.conn(), elsewhere, core.NormVersion, core.Drop.String()); err != nil {
		t.Fatalf("refute: %v", err)
	}
	if published(t, st, hash) {
		t.Fatal("two humans are below the quorum, so keep must not be served")
	}

	submitAs(t, mux, client(4), "", "", drop)
	if got := stored(t, st, hash); got.Verdict != core.Drop {
		t.Errorf("verdict = %v, want drop: without a standing quorum the saved submits count", got.Verdict)
	}
}

func TestRankGuardCountsLiveBacking(t *testing.T) {
	st := newTestStore(t)
	st.quorum = 3
	mux := testMux(st)
	hash := strings.Repeat("9", 64)

	// Three humans vote while their installs are too young to weigh anything,
	// so the stored count stays at zero; a day later they are a quorum.
	for _, c := range []int{1, 2, 3} {
		setAge(t, st, client(c), time.Hour)
		if code := voteAs(t, mux, client(c), hash, core.Keep); code != http.StatusOK {
			t.Fatalf("vote %d: status = %d", c, code)
		}
	}
	var votes int
	if err := st.conn().QueryRow(`SELECT votes FROM verdicts WHERE hash = ?`, hash).Scan(&votes); err != nil || votes != 0 {
		t.Fatalf("votes = %d (%v), want 0 while every backer is fresh", votes, err)
	}
	if published(t, st, hash) {
		t.Fatal("fresh backers must not publish")
	}
	for _, c := range []int{1, 2, 3} {
		setAge(t, st, client(c), 2*installMinAge)
	}
	if !published(t, st, hash) {
		t.Fatal("aged backers must publish the human verdict")
	}

	drop := core.SubmitEntry{Hash: hash, Verdict: core.Drop, Source: core.SourceRules}
	for _, c := range []int{4, 5, 6} {
		submitAs(t, mux, client(c), "", "", drop)
	}
	got := stored(t, st, hash)
	if got.Verdict != core.Keep || got.Source != core.SourceHuman {
		t.Fatalf("entry = %+v, want the human quorum to stand against lower-ranked machines", got)
	}

	// The refused drops are saved with their weight, three in all.
	for _, c := range []int{7, 8} {
		voteAs(t, mux, client(c), hash, core.Drop)
		if got := stored(t, st, hash); got.Verdict != core.Keep {
			t.Fatalf("verdict = %v after client %d, want keep: refused machines must not complete a human challenge", got.Verdict, c)
		}
	}
	for _, c := range []int{1, 2, 3} {
		if _, ref := reputation(t, st, client(c)); ref != 0 {
			t.Errorf("client %d refuted = %d, want 0 while its verdict stands", c, ref)
		}
	}
	voteAs(t, mux, client(9), hash, core.Drop)
	if got := stored(t, st, hash); got.Verdict != core.Drop {
		t.Errorf("verdict = %v, want drop: three humans outvote three humans", got.Verdict)
	}
}

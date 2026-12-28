package server

import (
	"fmt"
	"time"
)

const defaultQuorum = 3

const quarantineSchema = `
CREATE TABLE IF NOT EXISTS confirmations (
	hash         TEXT    NOT NULL,
	norm_version INTEGER NOT NULL,
	client_id    TEXT    NOT NULL,
	verdict      TEXT    NOT NULL,
	source_rank  INTEGER NOT NULL DEFAULT 0,
	created      INTEGER NOT NULL,
	refuted      INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (hash, norm_version, client_id)
);
`

// The mark is a flag on the confirmation, so an install carries at most one
// live refutation per hash however often the row flips. Once the mark expires
// or an operator resets it, the same confirmation can be refuted again.
func refute(ex execer, hash string, normVersion int, verdict string) error {
	if _, err := ex.Exec(
		`UPDATE confirmations SET refuted = 1
		 WHERE hash = ? AND norm_version = ? AND verdict = ? AND refuted = 0
		   AND client_id NOT IN (SELECT client_id FROM installs WHERE seeder = 1)`,
		hash, normVersion, verdict); err != nil {
		return fmt.Errorf("server: refute: %w", err)
	}
	return nil
}

func refutedCutoff() int64 { return time.Now().Add(-refutedTTL).Unix() }

// A live refutation keeps its date, or resubmitting would restart the 90 days.
// An expired one is cleared, or the new date would bring it back.
func confirm(ex execer, hash string, normVersion int, clientID, verdict, source string) error {
	cutoff := refutedCutoff()
	_, err := ex.Exec(
		`INSERT INTO confirmations (hash, norm_version, client_id, verdict, source_rank, created)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (hash, norm_version, client_id) DO UPDATE SET
		     verdict = excluded.verdict,
		     source_rank = excluded.source_rank,
		     created = CASE WHEN confirmations.refuted = 1 AND confirmations.created > ?
		                    THEN confirmations.created ELSE excluded.created END,
		     refuted = CASE WHEN confirmations.created > ? THEN confirmations.refuted ELSE 0 END
		 WHERE excluded.source_rank >= confirmations.source_rank`,
		hash, normVersion, clientID, verdict, sourceRank(source), time.Now().Unix(), cutoff, cutoff)
	if err != nil {
		return fmt.Errorf("server: quarantine: %w", err)
	}
	return nil
}

// The predicate the read paths use to decide whether a verdict is served. It
// has to agree with backers below: one count decides what is accepted, the
// other what is served, and a verdict accepted but never served — or served
// on backing that was refused — is the defect that keeps coming back.
// rankedBackers accepts on less than this sum, never on more, so a challenge
// it lets through is served too.
//
// Correlated on `v`, so the caller selects FROM verdicts v. Its placeholders
// are the two clamp bounds, the refutation cutoff and the age cutoff, in that
// order.
func backersOf(clamp string) string {
	return `(SELECT COALESCE(SUM(` + clamp + `), 0)
	         FROM confirmations c JOIN installs i ON i.client_id = c.client_id
	         WHERE c.hash = v.hash AND c.norm_version = v.norm_version
	           AND c.verdict = v.verdict AND i.created <= ?)`
}

func backersCutoff() int64 { return time.Now().Add(-installMinAge).Unix() }

func backers(ex queryer, clamp, hash string, normVersion int, verdict string) (int, error) {
	return rankedBackers(ex, clamp, hash, normVersion, verdict, 0)
}

func rankedBackers(ex queryer, clamp, hash string, normVersion int, verdict string, minRank int) (int, error) {
	cutoff := backersCutoff()
	var n int
	err := ex.QueryRow(
		`SELECT COALESCE(SUM(`+clamp+`), 0)
		 FROM confirmations c JOIN installs i ON i.client_id = c.client_id
		 WHERE c.hash = ? AND c.norm_version = ? AND c.verdict = ? AND i.created <= ?
		   AND c.source_rank >= ?`,
		installMaxWeit, refutedPenalty, refutedCutoff(), hash, normVersion, verdict, cutoff, minRank).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("server: quarantine: %w", err)
	}
	return n, nil
}

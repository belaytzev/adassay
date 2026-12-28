package pipeline

import (
	"context"
	"errors"
	"slices"
	"testing"

	"adassay.com/internal/core"
	"adassay.com/internal/judge"
	"adassay.com/internal/store"
)

const greyText = "Sponsored post: our favourite grinder of the year."

type fakeJudge struct {
	verdicts map[string]core.Verdict
	topic    string
	seen     []string
	calls    int
}

func (j *fakeJudge) Decide(topic string, segs []core.Segment) map[string]core.Verdict {
	j.calls++
	j.topic = topic
	for _, s := range segs {
		j.seen = append(j.seen, s.ID)
	}
	return j.verdicts
}

func TestJudgeDecidesGreyZone(t *testing.T) {
	cache := newCache()
	j := &fakeJudge{verdicts: map[string]core.Verdict{"s1": core.Drop}}
	p := &Pipeline{Cfg: testConfig(t), Cache: cache, Judge: j, Log: quiet()}

	res, err := p.Run(context.Background(), core.Result{
		Title:    "How to pick a grinder",
		Domain:   "example.com",
		Segments: []core.Segment{{ID: "s1", Text: greyText}, {ID: "s2", Text: plainText}},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if got := res.Segments[0].Verdict; got != core.Drop {
		t.Errorf("verdict = %v, want drop from the judge", got)
	}
	if !slices.Contains(res.Segments[0].Reasons, judge.Reason) {
		t.Errorf("reasons = %v, want %q among them", res.Segments[0].Reasons, judge.Reason)
	}
	if len(j.seen) != 1 || j.seen[0] != "s1" {
		t.Errorf("judge saw %v, want only the grey segment", j.seen)
	}
	if j.topic != "How to pick a grinder" {
		t.Errorf("topic = %q, want the document title", j.topic)
	}
	if len(cache.upserts) != 1 || cache.upserts[0].Source != core.SourceOllama {
		t.Fatalf("upserts = %+v, want one row from ollama", cache.upserts)
	}
	if got := cache.upserts[0].Hash; string(got) != string(store.Hash(greyText)) {
		t.Errorf("cached under the wrong hash")
	}
}

func TestJudgeSilenceLeavesFlag(t *testing.T) {
	for name, j := range map[string]Judge{
		"no judge":     nil,
		"no answer":    &fakeJudge{},
		"other ids":    &fakeJudge{verdicts: map[string]core.Verdict{"s9": core.Drop}},
		"empty answer": &fakeJudge{verdicts: map[string]core.Verdict{}},
	} {
		t.Run(name, func(t *testing.T) {
			cache := newCache()
			p := &Pipeline{Cfg: testConfig(t), Cache: cache, Judge: j, Log: quiet()}
			res := run(t, p, core.Segment{ID: "s1", Text: greyText})

			if got := res.Segments[0].Verdict; got != core.Flag {
				t.Errorf("verdict = %v, want flag", got)
			}
			if slices.Contains(res.Segments[0].Reasons, judge.Reason) {
				t.Errorf("reasons = %v, must not claim a judge verdict", res.Segments[0].Reasons)
			}
			if len(cache.upserts) != 0 {
				t.Errorf("an undecided flag is not a cache row: %v", cache.upserts)
			}
		})
	}
}

func TestJudgeSkipsSettledSegments(t *testing.T) {
	cache := newCache()
	cache.put(greyText, store.Record{Verdict: core.Flag, Source: core.SourceHuman})
	j := &fakeJudge{verdicts: map[string]core.Verdict{"s1": core.Drop}}
	p := &Pipeline{Cfg: testConfig(t), Cache: cache, Judge: j, Log: quiet()}

	res := run(t, p, core.Segment{ID: "s1", Text: greyText})

	if j.calls != 0 {
		t.Errorf("judge was asked about a human verdict: %v", j.seen)
	}
	if got := res.Segments[0].Verdict; got != core.Flag {
		t.Errorf("verdict = %v, want the cached flag", got)
	}
}

func TestJudgeIsNotAskedWithoutGreyZone(t *testing.T) {
	j := &fakeJudge{}
	p := &Pipeline{Cfg: testConfig(t), Judge: j, Log: quiet()}

	run(t, p, core.Segment{ID: "s1", Text: plainText}, core.Segment{ID: "s2", Text: adText, Links: adLinks})

	if j.calls != 0 {
		t.Errorf("judge called %d times with nothing to judge", j.calls)
	}
}

type cancellingCache struct {
	*fakeCache
	cancel context.CancelFunc
}

func (c cancellingCache) Upsert(rec store.Record) error {
	c.cancel()
	return c.fakeCache.Upsert(rec)
}

// The ad is stored after its rules ran, so the context ends past the last
// check of the segment loop, with s1 already waiting for the judge.
func TestACancelledRunDoesNotReachTheJudge(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	j := &fakeJudge{}
	p := &Pipeline{Cfg: testConfig(t), Cache: cancellingCache{newCache(), cancel}, Judge: j, Log: quiet()}

	_, err := p.Run(ctx, core.Result{Segments: []core.Segment{
		{ID: "s1", Text: greyText},
		{ID: "s2", Text: adText, Links: adLinks},
	}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if j.calls != 0 {
		t.Errorf("a cancelled run asked the judge about %v", j.seen)
	}
}

func TestSharedJudgeVerdictOnFlagIsNotDivergence(t *testing.T) {
	shared := &fakeShared{}
	shared.put(greyText, core.BucketEntry{Verdict: core.Drop, Source: core.SourceOllama, Reasons: []string{judge.Reason}})
	shared.put(adText, core.BucketEntry{Verdict: core.Keep, Source: core.SourceOllama, Reasons: []string{judge.Reason}})
	p := &Pipeline{Cfg: testConfig(t), Cache: newCache(), Shared: shared, Log: quiet()}

	res := run(t, p,
		core.Segment{ID: "s1", Text: greyText},
		core.Segment{ID: "s2", Text: adText, Links: adLinks})

	if got := res.Segments[0].Verdict; got != core.Drop {
		t.Errorf("verdict = %v, want the shared judge drop", got)
	}
	if p.Diverged != 1 {
		t.Errorf("Diverged = %d, want 1: only s2, where the rules said drop, not flag", p.Diverged)
	}
}

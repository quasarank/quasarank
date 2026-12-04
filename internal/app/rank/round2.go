package rank

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Round-2 and finalize helpers (Spec 3.3 Phases 3-4). They are pure: the job phases in
// job_round2.go and job_finalize.go own every read and write.

// bestPosition returns the best (lowest) position read for a pair, or nil when no read
// ranked. The result is a copy, never an alias of a read. The body is Spec 3.3 Phase 3
// step 2 verbatim, as is isSuspectMiss's.
func bestPosition(p PairReads) *int {
	var best *int
	for _, pos := range p.Reads {
		if pos != nil && (best == nil || *pos < *best) {
			v := *pos
			best = &v
		}
	}
	return best
}

// isSuspectMiss reports an answered pair that never ranked although its keyword is
// ranked. rankedKeywords: true if keyword ranked in a previous completed/partial run
// OR ranked on EITHER device (desktop or mobile) in the current run.
func isSuspectMiss(p PairReads, keywordRanked bool) bool {
	return p.Answered && bestPosition(p) == nil && keywordRanked
}

// rankedKeywords marks every keyword that an earlier finished run ranked (rankedEarlier
// is aligned with tasks) or that ranks on either device in this run.
func rankedKeywords(tasks []PostedTask, pairs []PairReads, rankedEarlier []bool) map[uuid.UUID]bool {
	ranked := make(map[uuid.UUID]bool, len(tasks))
	for i, t := range tasks {
		if (i < len(rankedEarlier) && rankedEarlier[i]) || (i < len(pairs) && bestPosition(pairs[i]) != nil) {
			ranked[t.KeywordID] = true
		}
	}
	return ranked
}

// selectToRead returns the indexes of the pairs to post again (Spec 3.3 Phase 3 step 2):
// while canReadAgain, every pair that is not waiting on a carried straggler, has fewer
// than MaxReadsPerCheck reads, and is either unanswered or a SuspectMiss.
func selectToRead(tasks []PostedTask, pairs []PairReads, ranked map[uuid.UUID]bool, waiting map[string]bool, canReadAgain bool) []int {
	if !canReadAgain {
		return nil
	}
	var out []int
	for i, t := range tasks {
		p := pairs[i]
		if waiting[pairKey(t.KeywordID, t.Device)] || len(p.Reads) >= MaxReadsPerCheck {
			continue
		}
		if !p.Answered || isSuspectMiss(p, ranked[t.KeywordID]) {
			out = append(out, i)
		}
	}
	return out
}

// mergeRead folds one round-2 read into its pair (Spec 3.3 Phase 3 step 3, saveReads):
// pos is the read position and answered reports that a SERP arrived (false for a failed
// or timed-out task). It reports whether the snapshot must be upserted: a better
// position, or the pair's first answer.
func mergeRead(p *PairReads, pos *int, answered bool) bool {
	best := bestPosition(*p)
	isBetter := pos != nil && (best == nil || *pos < *best)
	upsert := answered && (isBetter || !p.Answered)
	p.Reads = append(p.Reads, pos)
	p.Answered = p.Answered || answered
	return upsert
}

// pairKey identifies a (keyword, device) pair as "<kwID>:<device>", the task_post tag.
func pairKey(kwID uuid.UUID, device string) string {
	return kwID.String() + ":" + device
}

// partialMessage is the run error of a partial check (Spec 3.3 Phase 4 step 3). missed
// lists the unchecked (keyword, device) pairs in task order. Up to UncheckedKeywordsShown
// keyword names are listed; a keyword missed on only some of the configured devices, or
// on the single device of a one-device tracker, carries its device in parentheses.
func partialMessage(checked int, missed []PostedTask, devices []string) string {
	var order []uuid.UUID
	names := map[uuid.UUID]string{}
	missedOn := map[uuid.UUID][]string{}
	for _, t := range missed {
		if _, seen := names[t.KeywordID]; !seen {
			order = append(order, t.KeywordID)
			names[t.KeywordID] = t.Keyword
		}
		missedOn[t.KeywordID] = append(missedOn[t.KeywordID], t.Device)
	}

	shown := make([]string, 0, min(len(order), UncheckedKeywordsShown))
	for _, id := range order[:min(len(order), UncheckedKeywordsShown)] {
		name := names[id]
		if devs := missedOn[id]; len(devices) == 1 || len(devs) < len(devices) {
			name += " (" + strings.Join(devs, ", ") + ")"
		}
		shown = append(shown, name)
	}
	msg := fmt.Sprintf("Checked %d keyword(s). Not checked: %s", checked, strings.Join(shown, ", "))
	if more := len(order) - len(shown); more > 0 {
		msg += fmt.Sprintf(" and %d more", more)
	}
	return msg + "."
}

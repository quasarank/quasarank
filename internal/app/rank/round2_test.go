package rank

import (
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func posOf(p *int) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprint(*p)
}

func answeredReads(positions ...*int) PairReads {
	return PairReads{Reads: positions, Answered: true}
}

func TestRound2_BestPositionAndSuspectMiss(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    PairReads
		want *int
	}{
		{"miss then rank", answeredReads(nil, ptr(3)), ptr(3)},
		{"better second read", answeredReads(ptr(5), ptr(3)), ptr(3)},
		{"worse second read", answeredReads(ptr(3), ptr(5)), ptr(3)},
		{"two misses", answeredReads(nil, nil), nil},
		{"no reads", PairReads{}, nil},
	} {
		got := bestPosition(tc.p)
		if posOf(got) != posOf(tc.want) {
			t.Errorf("%s: bestPosition = %s, want %s", tc.name, posOf(got), posOf(tc.want))
		}
	}
	src := answeredReads(ptr(4))
	if best := bestPosition(src); best == src.Reads[0] {
		t.Error("bestPosition aliases a read; want a copy")
	}

	for _, tc := range []struct {
		name   string
		p      PairReads
		ranked bool
		want   bool
	}{
		{"answered miss of a ranked keyword", answeredReads(nil), true, true},
		{"answered miss of a never-ranked keyword", answeredReads(nil), false, false},
		{"unanswered pair", PairReads{Reads: []*int{nil}}, true, false},
		{"ranked read", answeredReads(ptr(4)), true, false},
		{"miss after a rank", answeredReads(ptr(4), nil), true, false},
	} {
		if got := isSuspectMiss(tc.p, tc.ranked); got != tc.want {
			t.Errorf("%s: isSuspectMiss = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A keyword is ranked when an earlier finished run ranked it or when either device
	// ranks in this run.
	k1, k2, k3 := uuid.New(), uuid.New(), uuid.New()
	tasks := []PostedTask{
		{KeywordID: k1, Device: DeviceDesktop}, {KeywordID: k1, Device: DeviceMobile},
		{KeywordID: k2, Device: DeviceDesktop}, {KeywordID: k2, Device: DeviceMobile},
		{KeywordID: k3, Device: DeviceDesktop}, {KeywordID: k3, Device: DeviceMobile},
	}
	pairs := []PairReads{answeredReads(nil), answeredReads(ptr(3)), answeredReads(nil), answeredReads(nil), answeredReads(nil), {Reads: []*int{nil}}}
	earlier := []bool{false, false, true, true, false, false}
	ranked := rankedKeywords(tasks, pairs, earlier)
	if !ranked[k1] || !ranked[k2] || ranked[k3] {
		t.Errorf("rankedKeywords = %v, want k1 (sibling device) and k2 (earlier run) only", ranked)
	}

	// mergeRead appends every read and upserts only a better position or a first answer.
	p := PairReads{Reads: []*int{nil}}
	if !mergeRead(&p, nil, true) || !p.Answered || len(p.Reads) != 2 {
		t.Errorf("first answer = %+v, want an upserted answered pair with 2 reads", p)
	}
	p = answeredReads(nil)
	if !mergeRead(&p, ptr(3), true) || posOf(bestPosition(p)) != "3" {
		t.Errorf("recovered rank = %+v, want an upsert at 3", p)
	}
	p = answeredReads(ptr(3))
	if mergeRead(&p, ptr(5), true) || posOf(bestPosition(p)) != "3" || len(p.Reads) != 2 {
		t.Errorf("worse read = %+v, want no upsert and best 3", p)
	}
	p = answeredReads(nil)
	if mergeRead(&p, nil, true) || len(p.Reads) != 2 {
		t.Errorf("second miss = %+v, want no upsert and 2 reads", p)
	}
	p = PairReads{Reads: []*int{}}
	if mergeRead(&p, nil, false) || p.Answered || len(p.Reads) != 1 {
		t.Errorf("failed straggler read = %+v, want no upsert, unanswered, 1 read", p)
	}
}

func TestRound2_SelectToRead(t *testing.T) {
	ids := make([]uuid.UUID, 6)
	tasks := make([]PostedTask, len(ids))
	for i := range ids {
		ids[i] = uuid.New()
		tasks[i] = PostedTask{KeywordID: ids[i], Keyword: fmt.Sprintf("kw%d", i), Device: DeviceDesktop}
	}
	pairs := []PairReads{
		answeredReads(nil),      // 0: suspect miss of a ranked keyword
		{Reads: []*int{}},       // 1: carried straggler still in flight
		answeredReads(nil, nil), // 2: ranked, but already read twice
		{Reads: []*int{nil}},    // 3: unanswered round-1 failure
		answeredReads(nil),      // 4: answered miss of a never-ranked keyword
		answeredReads(ptr(4)),   // 5: ranked read
	}
	ranked := map[uuid.UUID]bool{ids[0]: true, ids[1]: true, ids[2]: true, ids[5]: true}
	waiting := map[string]bool{pairKey(ids[1], DeviceDesktop): true}

	if got := selectToRead(tasks, pairs, ranked, waiting, true); !slices.Equal(got, []int{0, 3}) {
		t.Errorf("selectToRead = %v, want [0 3]", got)
	}
	if got := selectToRead(tasks, pairs, ranked, waiting, false); len(got) != 0 {
		t.Errorf("selectToRead after the read window = %v, want none", got)
	}
	// An unanswered straggler that is no longer waiting is selected.
	if got := selectToRead(tasks, pairs, ranked, nil, true); !slices.Equal(got, []int{0, 1, 3}) {
		t.Errorf("selectToRead without waiting keys = %v, want [0 1 3]", got)
	}
	if got, want := pairKey(ids[0], DeviceMobile), ids[0].String()+":mobile"; got != want {
		t.Errorf("pairKey = %q, want %q", got, want)
	}
}

func TestRound2_PartialMessage(t *testing.T) {
	kw4 := PostedTask{KeywordID: uuid.New(), Keyword: "kw4", Device: DeviceDesktop}
	if got, want := partialMessage(3, []PostedTask{kw4}, []string{DeviceDesktop}), "Checked 3 keyword(s). Not checked: kw4 (desktop)."; got != want {
		t.Errorf("desktop-only partial = %q, want %q", got, want)
	}

	both := []string{DeviceDesktop, DeviceMobile}
	var missed []PostedTask
	for i := 1; i <= 14; i++ {
		id := uuid.New()
		for _, dev := range both {
			missed = append(missed, PostedTask{KeywordID: id, Keyword: fmt.Sprintf("kw%d", i), Device: dev})
		}
	}
	want := "Checked 6 keyword(s). Not checked: kw1, kw2, kw3, kw4, kw5, kw6, kw7, kw8, kw9, kw10 and 4 more."
	if got := partialMessage(6, missed, both); got != want {
		t.Errorf("14 misses on both devices = %q, want %q", got, want)
	}

	// On a two-device tracker only a single-device miss carries its device.
	mixed := []PostedTask{
		{KeywordID: kw4.KeywordID, Keyword: "kw4", Device: DeviceMobile},
		missed[0], missed[1],
	}
	if got, want := partialMessage(19, mixed, both), "Checked 19 keyword(s). Not checked: kw4 (mobile), kw1."; got != want {
		t.Errorf("mixed partial = %q, want %q", got, want)
	}
}

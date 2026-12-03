package helpers

import (
	"reflect"
	"testing"
)

func keysOf(ms []OrderMember) []string {
	out := []string{}
	for _, m := range ms {
		out = append(out, m.Key)
	}
	return out
}

func TestOrderMoveSet(t *testing.T) {
	cases := []struct {
		name     string
		in       []OrderMember
		wantMove []string
		wantKeep []string
		wantErr  bool
	}{
		{"in order, not adjacent", []OrderMember{{"a", 1, 10, false}, {"b", 2, 50, false}, {"c", 3, 51, false}}, []string{}, []string{"a", "b", "c"}, false},
		{"swap of two", []OrderMember{{"a", 2, 10, false}, {"b", 1, 20, false}}, []string{"b"}, []string{"a"}, false},
		{"one out of place", []OrderMember{{"a", 1, 10, false}, {"b", 2, 20, false}, {"c", 3, 5, false}}, []string{"c"}, []string{"a", "b"}, false},
		{"reversed", []OrderMember{{"a", 3, 1, false}, {"b", 2, 2, false}, {"c", 1, 3, false}}, []string{"c", "b"}, []string{"a"}, false},
		{"fixed member forces the other to move", []OrderMember{{"a", 2, 10, true}, {"b", 1, 20, false}}, []string{"b"}, []string{"a"}, false},
		{"fixed kept over a longer free run", []OrderMember{{"x", 9, 1, true}, {"a", 1, 2, false}, {"b", 2, 3, false}, {"c", 3, 4, false}}, []string{"a", "b", "c"}, []string{"x"}, false},
		{"two fixed out of order", []OrderMember{{"a", 2, 10, true}, {"b", 1, 20, true}}, nil, nil, true},
		{"free between fixed", []OrderMember{{"a", 1, 1, true}, {"m", 5, 2, false}, {"n", 2, 3, false}, {"b", 3, 4, true}}, []string{"m"}, []string{"a", "n", "b"}, false},
		{"empty", nil, []string{}, []string{}, false},
	}
	for _, c := range cases {
		move, keep, err := OrderMoveSet(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: wantErr=%v got %v", c.name, c.wantErr, err)
			continue
		}
		if c.wantErr {
			continue
		}
		if !reflect.DeepEqual(keysOf(move), c.wantMove) {
			t.Errorf("%s: move = %v, want %v", c.name, keysOf(move), c.wantMove)
		}
		if !reflect.DeepEqual(keysOf(keep), c.wantKeep) {
			t.Errorf("%s: keep = %v, want %v", c.name, keysOf(keep), c.wantKeep)
		}
	}
}

// The members kept by a plan-time run (nothing fixed) must still be a valid
// answer at apply time, when they are fixed: the same members move.
func TestOrderMoveSet_PlanApplyAgree(t *testing.T) {
	in := []OrderMember{{"a", 4, 1, false}, {"b", 1, 2, false}, {"c", 3, 3, false}, {"d", 2, 4, false}, {"e", 5, 5, false}}
	move, keep, err := OrderMoveSet(in)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, k := range keep {
		kept[k.Key] = true
	}
	for i := range in {
		in[i].Fixed = kept[in[i].Key]
	}
	move2, _, err := OrderMoveSet(in)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(keysOf(move), keysOf(move2)) {
		t.Errorf("plan moves %v, apply moves %v", keysOf(move), keysOf(move2))
	}
}

func TestOrderAnchor(t *testing.T) {
	placed := []OrderMember{{"a", 1, 10, false}, {"c", 3, 30, false}}
	if a, before, ok := OrderAnchor(placed, 2); !ok || a.Key != "c" || !before {
		t.Errorf("rank 2: got %v before=%v ok=%v", a, before, ok)
	}
	if a, before, ok := OrderAnchor(placed, 9); !ok || a.Key != "c" || before {
		t.Errorf("rank 9: got %v before=%v ok=%v", a, before, ok)
	}
	if _, _, ok := OrderAnchor(nil, 1); ok {
		t.Error("empty placed: expected ok=false")
	}
	got := OrderInsert(placed, OrderMember{"b", 2, 0, false})
	if !reflect.DeepEqual(keysOf(got), []string{"a", "b", "c"}) {
		t.Errorf("insert: %v", keysOf(got))
	}
}

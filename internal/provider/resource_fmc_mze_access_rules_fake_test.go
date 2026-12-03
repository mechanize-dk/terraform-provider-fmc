// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// SPDX-License-Identifier: MPL-2.0

// Tests of fmc_mze_access_rules' reconcile logic against an in-memory fake of
// the FMC access-rules API. The fake implements the behaviour verified on FMC
// 10.1.1 (see PATCHES.md "Patch 14"): bulk POST is all-or-nothing on a
// duplicate name and honours insertBefore/insertAfter; a bulk PUT with
// insertBefore/insertAfter moves a rule and gives it a new id; a bulk DELETE
// with one unknown id fails with 404 and deletes nothing.
//
// The point of the fake is to make the index race reproducible: a hook can
// change the policy between two of the provider's requests, the way another
// tenant's apply does on a shared policy.

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/netascode/go-fmc"
	"golang.org/x/time/rate"
)

const fakeRulesPath = "/api/fmc_config/v1/domain/dom/policy/accesspolicies/acp/accessrules"

type fakeRule struct {
	id, name, category string
	body               map[string]any
}

type fakeFMC struct {
	mu       sync.Mutex
	rules    []fakeRule // top to bottom
	nextID   int
	requests []string // "METHOD path?query"
	// hook runs before each request is handled, without the lock held by the
	// caller's view: it may call insertForeign. Returning a non-empty string
	// makes the request fail with HTTP 400 and that message.
	hook func(f *fakeFMC, method, uri string) string
}

func (f *fakeFMC) newID() string {
	f.nextID++
	return fmt.Sprintf("id-%04d", f.nextID)
}

// insertForeign adds a rule of "another tenant" at the top of the policy,
// shifting every ruleIndex below it. Caller must hold no lock.
func (f *fakeFMC) insertForeign() {
	f.rules = append([]fakeRule{{id: f.newID(), name: fmt.Sprintf("foreign-%d", f.nextID), category: "other", body: map[string]any{}}}, f.rules...)
}

func (f *fakeFMC) render(i int) map[string]any {
	r := f.rules[i]
	out := map[string]any{}
	for k, v := range r.body {
		out[k] = v
	}
	out["id"], out["name"] = r.id, r.name
	out["metadata"] = map[string]any{"ruleIndex": i + 1, "category": r.category, "section": "Default"}
	return out
}

func (f *fakeFMC) indexOf(id string) int {
	for i, r := range f.rules {
		if r.id == id {
			return i
		}
	}
	return -1
}

func (f *fakeFMC) names(category string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.rules {
		if r.category == category {
			out = append(out, r.name)
		}
	}
	return out
}

func (f *fakeFMC) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, method+" "+fakeRulesPath) {
			n++
		}
	}
	return n
}

func fakeError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"category": "FRAMEWORK", "severity": "ERROR", "messages": []map[string]string{{"description": msg}}}})
}

// insertAt puts rule r at the position the query asks for: before/after the
// rule that currently has the given ruleIndex, else at the end.
func (f *fakeFMC) anchor(q map[string][]string) (anchorID string, before bool, ok bool) {
	for _, p := range []struct {
		name   string
		before bool
	}{{"insertBefore", true}, {"insertAfter", false}} {
		if v := q[p.name]; len(v) == 1 {
			n, err := strconv.Atoi(v[0])
			if err != nil || n < 1 || n > len(f.rules) {
				return "", false, false
			}
			return f.rules[n-1].id, p.before, true
		}
	}
	return "", false, true
}

func (f *fakeFMC) place(rules []fakeRule, anchorID string, before bool) {
	at := len(f.rules)
	if anchorID != "" {
		at = f.indexOf(anchorID)
		if !before {
			at++
		}
	}
	out := append([]fakeRule{}, f.rules[:at]...)
	out = append(out, rules...)
	f.rules = append(out, f.rules[at:]...)
}

func (f *fakeFMC) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req.Method+" "+req.URL.RequestURI())
	w.Header().Set("Content-Type", "application/json")

	switch {
	case strings.HasSuffix(req.URL.Path, "/auth/generatetoken"):
		w.Header().Set("X-auth-access-token", "token")
		w.Header().Set("X-auth-refresh-token", "refresh")
		w.Header().Set("DOMAIN_UUID", "dom")
		w.Header().Set("DOMAINS", `[{"name":"Global","uuid":"dom"}]`)
		w.WriteHeader(http.StatusNoContent)
		return
	case strings.HasSuffix(req.URL.Path, "/info/serverversion"):
		_, _ = w.Write([]byte(`{"items":[{"serverVersion":"10.1.1 (build 1)"}]}`))
		return
	case !strings.HasPrefix(req.URL.Path, fakeRulesPath):
		fakeError(w, http.StatusNotFound, "Resource not found.")
		return
	}

	if f.hook != nil {
		if msg := f.hook(f, req.Method, req.URL.RequestURI()); msg != "" {
			fakeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	id := strings.TrimPrefix(strings.TrimPrefix(req.URL.Path, fakeRulesPath), "/")
	q := req.URL.Query()
	raw, _ := io.ReadAll(req.Body)

	switch {
	case req.Method == http.MethodGet && id != "":
		i := f.indexOf(id)
		if i < 0 {
			fakeError(w, http.StatusNotFound, "Resource not found.")
			return
		}
		_ = json.NewEncoder(w).Encode(f.render(i))

	case req.Method == http.MethodGet:
		items := []map[string]any{}
		for i := range f.rules {
			items = append(items, f.render(i))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})

	case req.Method == http.MethodPost:
		var bodies []map[string]any
		if err := json.Unmarshal(raw, &bodies); err != nil {
			fakeError(w, http.StatusBadRequest, "bad body")
			return
		}
		for _, b := range bodies {
			for _, r := range f.rules {
				if r.name == b["name"] {
					fakeError(w, http.StatusBadRequest, fmt.Sprintf("A rule with the name \"%v\" already exists. Choose a new name.", b["name"]))
					return
				}
			}
		}
		anchorID, before, ok := f.anchor(q)
		if !ok {
			fakeError(w, http.StatusBadRequest, "Index entered is out of range")
			return
		}
		var added []fakeRule
		for _, b := range bodies {
			added = append(added, fakeRule{id: f.newID(), name: fmt.Sprint(b["name"]), category: q.Get("category"), body: b})
		}
		f.place(added, anchorID, before)
		items := []map[string]any{}
		for _, r := range added {
			items = append(items, f.render(f.indexOf(r.id)))
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})

	case req.Method == http.MethodPut && id != "":
		i := f.indexOf(id)
		if i < 0 {
			fakeError(w, http.StatusNotFound, "Resource not found.")
			return
		}
		var b map[string]any
		if err := json.Unmarshal(raw, &b); err != nil {
			fakeError(w, http.StatusBadRequest, "bad body")
			return
		}
		f.rules[i].body, f.rules[i].name = b, fmt.Sprint(b["name"])
		_ = json.NewEncoder(w).Encode(f.render(i))

	case req.Method == http.MethodPut: // bulk PUT with insertBefore/insertAfter: a move
		var bodies []map[string]any
		if err := json.Unmarshal(raw, &bodies); err != nil || len(bodies) != 1 {
			fakeError(w, http.StatusBadRequest, "bad body")
			return
		}
		anchorID, before, ok := f.anchor(q)
		if !ok || anchorID == "" {
			fakeError(w, http.StatusBadRequest, "Index entered is out of range")
			return
		}
		old := f.indexOf(fmt.Sprint(bodies[0]["id"]))
		if old < 0 {
			fakeError(w, http.StatusNotFound, "Resource not found.")
			return
		}
		moved := fakeRule{id: f.newID(), name: fmt.Sprint(bodies[0]["name"]), category: f.rules[old].category, body: bodies[0]}
		f.rules = append(f.rules[:old], f.rules[old+1:]...)
		if f.indexOf(anchorID) < 0 { // moved relative to itself
			f.place([]fakeRule{moved}, "", false)
		} else {
			f.place([]fakeRule{moved}, anchorID, before)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{f.render(f.indexOf(moved.id))}})

	case req.Method == http.MethodDelete:
		ids := []string{id}
		if id == "" {
			ids = strings.Split(strings.TrimPrefix(q.Get("filter"), "ids:"), ",")
		}
		for _, one := range ids {
			if f.indexOf(one) < 0 {
				fakeError(w, http.StatusNotFound, "Resource not found.")
				return
			}
		}
		for _, one := range ids {
			i := f.indexOf(one)
			f.rules = append(f.rules[:i], f.rules[i+1:]...)
		}
		_, _ = w.Write([]byte(`{}`))

	default:
		fakeError(w, http.StatusMethodNotAllowed, "unsupported")
	}
}

func newFakeFMC(t *testing.T) (*fakeFMC, *MzeAccessRulesResource) {
	t.Helper()
	fake := &fakeFMC{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client, err := fmc.NewClient(server.URL, "user", "password", fmc.MaxRetries(0))
	if err != nil {
		t.Fatalf("fake FMC client: %v", err)
	}
	client.RateLimiter = rate.NewLimiter(rate.Inf, 1)
	return fake, &MzeAccessRulesResource{client: &client}
}

func fakeItem(name, group string, rank int64) MzeAccessRulesItem {
	it := MzeAccessRulesItem{OrderGroup: types.StringNull(), OrderRank: types.Int64Null()}
	it.Id = types.StringUnknown()
	it.Name = types.StringValue(name)
	it.Action = types.StringValue("ALLOW")
	it.VariableSetId = types.StringUnknown()
	if group != "" {
		it.OrderGroup, it.OrderRank = types.StringValue(group), types.Int64Value(rank)
	}
	return it
}

func fakeModel(items map[string]MzeAccessRulesItem) MzeAccessRules {
	return MzeAccessRules{
		Id:                    types.StringValue("res"),
		Domain:                types.StringNull(),
		AccessControlPolicyId: types.StringValue("acp"),
		CategoryName:          types.StringValue("cat"),
		Section:               types.StringNull(),
		Items:                 items,
	}
}

// apply runs reconcile and returns the resulting "state".
func fakeApply(t *testing.T, r *MzeAccessRulesResource, plan, current MzeAccessRules, movable map[string]bool) (MzeAccessRules, diag.Diagnostics, error) {
	t.Helper()
	var diags diag.Diagnostics
	work, err := r.reconcile(context.Background(), plan, current, movable, &diags)
	next := plan
	next.Items = work
	return next, diags, err
}

func wantOrder(t *testing.T, fake *fakeFMC, want ...string) {
	t.Helper()
	got := fake.names("cat")
	pos := map[string]int{}
	for i, n := range got {
		pos[n] = i
	}
	for i := 1; i < len(want); i++ {
		a, okA := pos[want[i-1]]
		b, okB := pos[want[i]]
		if !okA || !okB || a >= b {
			t.Fatalf("want %v in this relative order, category is %v", want, got)
		}
	}
}

func TestMzeReconcile_CreateAppendsGroupInRankOrder(t *testing.T) {
	fake, r := newFakeFMC(t)
	plan := fakeModel(map[string]MzeAccessRulesItem{
		"k3": fakeItem("g-three", "g", 3), "k1": fakeItem("g-one", "g", 1), "k2": fakeItem("g-two", "g", 2),
		"u1": fakeItem("plain-1", "", 0), "u2": fakeItem("plain-2", "", 0),
	})
	state, _, err := fakeApply(t, r, plan, fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder(t, fake, "g-one", "g-two", "g-three")
	if n := fake.count("POST"); n != 1 {
		t.Errorf("want 1 bulk POST, got %d", n)
	}
	if n := fake.count("PUT"); n != 0 {
		t.Errorf("want no PUT, got %d", n)
	}
	for key, item := range state.Items {
		if item.Id.IsUnknown() || item.Id.ValueString() == "" || item.VariableSetId.IsUnknown() {
			t.Errorf("key %s: computed values not resolved: id=%v variable_set_id=%v", key, item.Id, item.VariableSetId)
		}
	}
}

func TestMzeReconcile_InsertMemberBetween(t *testing.T) {
	fake, r := newFakeFMC(t)
	first := fakeModel(map[string]MzeAccessRulesItem{"a": fakeItem("m-a", "g", 1), "c": fakeItem("m-c", "g", 3), "u": fakeItem("plain", "", 0)})
	state, _, err := fakeApply(t, r, first, fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for k, it := range state.Items {
		ids[k] = it.Id.ValueString()
	}
	second := fakeModel(map[string]MzeAccessRulesItem{"a": state.Items["a"], "c": state.Items["c"], "u": state.Items["u"], "b": fakeItem("m-b", "g", 2)})
	puts := fake.count("PUT")
	state, _, err = fakeApply(t, r, second, state, map[string]bool{"b": true})
	if err != nil {
		t.Fatal(err)
	}
	wantOrder(t, fake, "m-a", "m-b", "m-c")
	if fake.count("PUT") != puts {
		t.Errorf("no rule should be moved or updated")
	}
	for k, id := range ids {
		if state.Items[k].Id.ValueString() != id {
			t.Errorf("key %s changed id", k)
		}
	}
}

// Another writer adds a rule above ours between the provider's read of the
// anchor's index and its positional POST: the new member lands one place too
// high, above rank 1. The verify step must notice and re-place it.
func TestMzeReconcile_IndexRaceIsRepaired(t *testing.T) {
	fake, r := newFakeFMC(t)
	state, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": fakeItem("m-a", "g", 1), "c": fakeItem("m-c", "g", 3)}), fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	idA, idC := state.Items["a"].Id.ValueString(), state.Items["c"].Id.ValueString()
	raced := false
	fake.hook = func(f *fakeFMC, method, uri string) string {
		if method == http.MethodPost && strings.Contains(uri, "insertBefore=") && !raced {
			raced = true
			f.insertForeign()
		}
		return ""
	}
	plan := fakeModel(map[string]MzeAccessRulesItem{"a": state.Items["a"], "c": state.Items["c"], "b": fakeItem("m-b", "g", 2)})
	state, _, err = fakeApply(t, r, plan, state, map[string]bool{"b": true})
	if err != nil {
		t.Fatalf("the race should have been repaired, got: %v", err)
	}
	if !raced {
		t.Fatal("the race was not triggered; the test is not testing anything")
	}
	wantOrder(t, fake, "m-a", "m-b", "m-c")
	if state.Items["a"].Id.ValueString() != idA || state.Items["c"].Id.ValueString() != idC {
		t.Error("members the plan did not move must keep their id")
	}
	if got := state.Items["b"].Id.ValueString(); fake.indexOfLocked(got) < 0 {
		t.Errorf("state id %s of the re-placed member does not exist on the FMC", got)
	}
}

// When the policy never stops changing, the apply must fail and name the
// group — not report success with a group that may be out of order.
func TestMzeReconcile_PermanentChurnFailsLoudly(t *testing.T) {
	fake, r := newFakeFMC(t)
	state, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": fakeItem("m-a", "g", 1), "c": fakeItem("m-c", "g", 3)}), fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.hook = func(f *fakeFMC, method, uri string) string {
		if method == http.MethodGet {
			f.insertForeign() // every index read is stale by the next one
		}
		return ""
	}
	plan := fakeModel(map[string]MzeAccessRulesItem{"a": state.Items["a"], "c": state.Items["c"], "b": fakeItem("m-b", "g", 2)})
	_, _, err = fakeApply(t, r, plan, state, map[string]bool{"b": true})
	if err == nil || !strings.Contains(err.Error(), `"g"`) {
		t.Fatalf("want an error naming group g, got: %v", err)
	}
}

// Members whose id the plan promised to keep are never moved: if they are out
// of order at apply time, the apply fails before changing anything.
func TestMzeReconcile_UnplannedMoveIsRefused(t *testing.T) {
	fake, r := newFakeFMC(t)
	state, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": fakeItem("m-a", "g", 1), "c": fakeItem("m-c", "g", 3)}), fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Swap the ranks, but claim (as a stale plan would) that nothing moves.
	a, c := state.Items["a"], state.Items["c"]
	a.OrderRank, c.OrderRank = types.Int64Value(3), types.Int64Value(1)
	before := fake.count("PUT") + fake.count("POST") + fake.count("DELETE")
	_, _, err = fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": a, "c": c}), state, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "m-a") || !strings.Contains(err.Error(), `"g"`) {
		t.Fatalf("want an error naming the group and its rules, got: %v", err)
	}
	if after := fake.count("PUT") + fake.count("POST") + fake.count("DELETE"); after != before {
		t.Errorf("nothing may be written, but %d write(s) happened", after-before)
	}
	wantOrder(t, fake, "m-a", "m-c")
}

func TestMzeReconcile_PlannedMoveKeepsOthers(t *testing.T) {
	fake, r := newFakeFMC(t)
	state, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": fakeItem("m-a", "g", 1), "b": fakeItem("m-b", "g", 2), "c": fakeItem("m-c", "g", 3)}), fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := state.Items["a"], state.Items["b"], state.Items["c"]
	a.OrderRank, b.OrderRank = types.Int64Value(2), types.Int64Value(1)
	oldA, oldB, oldC := a.Id.ValueString(), b.Id.ValueString(), c.Id.ValueString()
	// ModifyPlan would mark exactly one of a/b as moving; say b.
	state, _, err = fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": a, "b": b, "c": c}), state, map[string]bool{"b": true})
	if err != nil {
		t.Fatal(err)
	}
	wantOrder(t, fake, "m-b", "m-a", "m-c")
	if state.Items["a"].Id.ValueString() != oldA || state.Items["c"].Id.ValueString() != oldC {
		t.Error("a and c must keep their ids")
	}
	if state.Items["b"].Id.ValueString() == oldB {
		t.Error("the moved member must carry the new id the FMC assigned")
	}
}

func TestMzeReconcile_AdoptsExistingRule(t *testing.T) {
	fake, r := newFakeFMC(t)
	fake.rules = []fakeRule{{id: "pre-existing", name: "taken", category: "cat", body: map[string]any{"name": "taken", "action": "BLOCK"}}}
	plan := fakeModel(map[string]MzeAccessRulesItem{"k1": fakeItem("taken", "", 0), "k2": fakeItem("fresh", "", 0)})
	state, diags, err := fakeApply(t, r, plan, fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Items["k1"].Id.ValueString(); got != "pre-existing" {
		t.Errorf("adopted rule must keep its id, got %s", got)
	}
	if len(fake.names("cat")) != 2 {
		t.Errorf("want 2 rules, no duplicate: %v", fake.names("cat"))
	}
	if diags.WarningsCount() != 1 || !strings.Contains(diags.Warnings()[0].Detail(), "pre-existing") {
		t.Errorf("want one warning naming the adopted id, got %v", diags)
	}
	fake.mu.Lock()
	action := fake.rules[fake.indexOf("pre-existing")].body["action"]
	fake.mu.Unlock()
	if action != "ALLOW" {
		t.Errorf("adopted rule must be overwritten with the configured values, action is %v", action)
	}
}

func TestMzeReconcile_AdoptRefusesOtherCategory(t *testing.T) {
	fake, r := newFakeFMC(t)
	fake.rules = []fakeRule{{id: "theirs", name: "taken", category: "other", body: map[string]any{"name": "taken"}}}
	_, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"k1": fakeItem("taken", "", 0)}), fakeModel(nil), nil)
	if err == nil || !strings.Contains(err.Error(), `"other"`) {
		t.Fatalf("want an error naming the other category, got: %v", err)
	}
}

// A failure part-way must leave a state that matches the FMC: created ids are
// kept, and rules that were not deleted stay.
func TestMzeReconcile_PartialFailureKeepsTruth(t *testing.T) {
	fake, r := newFakeFMC(t)
	state, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"keep": fakeItem("keep", "", 0), "change": fakeItem("change", "", 0), "remove": fakeItem("remove", "", 0)}), fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	changed := state.Items["change"]
	changed.Action = types.StringValue("BLOCK")
	plan := fakeModel(map[string]MzeAccessRulesItem{"keep": state.Items["keep"], "change": changed, "new": fakeItem("new", "", 0)})
	fake.hook = func(_ *fakeFMC, method, uri string) string {
		if method == http.MethodPut {
			return "simulated failure"
		}
		return ""
	}
	next, _, err := fakeApply(t, r, plan, state, map[string]bool{"new": true})
	if err == nil || !strings.Contains(err.Error(), "simulated failure") {
		t.Fatalf("want the simulated failure, got: %v", err)
	}
	if _, ok := next.Items["new"]; !ok || next.Items["new"].Id.IsUnknown() {
		t.Error("the created rule must be in state with its id")
	}
	if _, ok := next.Items["remove"]; !ok {
		t.Error("the rule that was not deleted must stay in state")
	}
	if next.Items["change"].Action.ValueString() != "ALLOW" {
		t.Error("the rule whose PUT failed must keep its old values in state")
	}
	if got := len(fake.names("cat")); got != 4 {
		t.Errorf("want 4 rules on the FMC (3 old + 1 new, none deleted), got %d", got)
	}
}

func TestMzeReconcile_DeleteToleratesMissingRule(t *testing.T) {
	fake, r := newFakeFMC(t)
	state, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{"a": fakeItem("a-rule", "", 0), "b": fakeItem("b-rule", "", 0)}), fakeModel(nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	i := fake.indexOf(state.Items["a"].Id.ValueString())
	fake.rules = append(fake.rules[:i], fake.rules[i+1:]...) // deleted behind our back
	fake.mu.Unlock()
	next, _, err := fakeApply(t, r, fakeModel(map[string]MzeAccessRulesItem{}), state, map[string]bool{})
	if err != nil {
		t.Fatalf("a rule that is already gone counts as deleted, got: %v", err)
	}
	if len(next.Items) != 0 || len(fake.names("cat")) != 0 {
		t.Errorf("want nothing left, state=%d fmc=%v", len(next.Items), fake.names("cat"))
	}
}

func (f *fakeFMC) indexOfLocked(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.indexOf(id)
}

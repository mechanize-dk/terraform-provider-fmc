// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// SPDX-License-Identifier: MPL-2.0

// This file is part of the mechanize-dk fork of terraform-provider-fmc and
// has no upstream counterpart. See PATCHES.md "Patch 14".
//
// Ordered groups of fmc_mze_access_rules.
//
// The only guarantee: the members of one order_group sit in ascending
// order_rank. They need not be adjacent, and nothing is checked or changed
// about their position relative to any other rule. What a rule contains is
// never looked at.
//
// FMC facts this relies on (verified on 10.1.1):
//   - a bulk POST with insertBefore/insertAfter=<ruleIndex> places the rules,
//     in list order, at that position; without them it appends to the category;
//   - a bulk PUT with insertBefore/insertAfter moves a rule in one call, but
//     the FMC gives the moved rule a NEW id. A move is therefore only allowed
//     for a member whose id the plan left unknown (ModifyPlan predicts those
//     from the positions Read stored in private state);
//   - ruleIndex counts across the whole policy and shifts whenever anybody adds
//     or removes a rule above, so it is read right before each positional call
//     and every touched group is verified afterwards.

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/CiscoDevNet/terraform-provider-fmc/internal/provider/helpers"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/tidwall/gjson"
)

// mzePositionsKey is the private-state key under which Read stores the
// ruleIndex of every rule (JSON object: rule id -> index).
const mzePositionsKey = "mze_order"

// mzeMaxOrderRepairs is how many times a group found out of order after the
// apply is re-placed before the apply fails.
const mzeMaxOrderRepairs = 3

func mzeSetPositions(ctx context.Context, private helpers.SetKeyer, positions map[string]int64) diag.Diagnostics {
	raw, err := json.Marshal(positions)
	if err != nil {
		var diags diag.Diagnostics
		diags.AddWarning("Rule positions not stored", fmt.Sprintf("Could not encode rule positions: %s. Order drift of ordered groups will not be detected by the next plan.", err))
		return diags
	}
	return private.SetKey(ctx, mzePositionsKey, raw)
}

// ─── Plan-time helpers (work on raw values; items may hold unknowns) ─────────

type mzeOrderAttrs struct {
	group types.String
	rank  types.Int64
	id    types.String
}

// mzeReadOrderAttrs extracts order_group, order_rank and id of every item
// without decoding the whole item (which fails on unknown collections).
// complete is false when the map or one of its items is unknown.
func mzeReadOrderAttrs(items types.Map) (out map[string]mzeOrderAttrs, complete bool) {
	out = map[string]mzeOrderAttrs{}
	if items.IsNull() {
		return out, true
	}
	if items.IsUnknown() {
		return out, false
	}
	complete = true
	for key, value := range items.Elements() {
		object, ok := value.(types.Object)
		if !ok || object.IsUnknown() || object.IsNull() {
			complete = false
			continue
		}
		attrs := object.Attributes()
		entry := mzeOrderAttrs{group: types.StringNull(), rank: types.Int64Null(), id: types.StringNull()}
		if v, ok := attrs["order_group"].(types.String); ok {
			entry.group = v
		}
		if v, ok := attrs["order_rank"].(types.Int64); ok {
			entry.rank = v
		}
		if v, ok := attrs["id"].(types.String); ok {
			entry.id = v
		}
		out[key] = entry
	}
	return out, complete
}

func mzeSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ValidateConfig rejects ordered-group mistakes at plan time.
func (r *MzeAccessRulesResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var items types.Map
	if diags := req.Config.GetAttribute(ctx, path.Root("items"), &items); diags.HasError() {
		resp.Diagnostics.Append(diags...)
		return
	}
	attrs, complete := mzeReadOrderAttrs(items)

	type member struct {
		key  string
		rank int64
	}
	groups := map[string][]member{}
	for _, key := range mzeSortedKeys(attrs) {
		a := attrs[key]
		itemPath := path.Root("items").AtMapKey(key)
		if a.group.IsUnknown() || a.rank.IsUnknown() {
			complete = false // cannot judge this item, nor the size of any group
			continue
		}
		hasGroup := !a.group.IsNull() && a.group.ValueString() != ""
		switch {
		case hasGroup && a.rank.IsNull():
			resp.Diagnostics.AddAttributeError(itemPath.AtName("order_rank"), "Missing order_rank",
				fmt.Sprintf("Item %q sets order_group %q but no order_rank. A member of an ordered group needs a rank.", key, a.group.ValueString()))
		case !hasGroup && !a.rank.IsNull():
			resp.Diagnostics.AddAttributeError(itemPath.AtName("order_group"), "Missing order_group",
				fmt.Sprintf("Item %q sets order_rank %d but no order_group. A rank only has a meaning inside an ordered group.", key, a.rank.ValueInt64()))
		case hasGroup:
			groups[a.group.ValueString()] = append(groups[a.group.ValueString()], member{key, a.rank.ValueInt64()})
		}
	}

	for _, group := range mzeSortedKeys(groups) {
		members := groups[group]
		byRank := map[int64]string{}
		for _, m := range members {
			if other, dup := byRank[m.rank]; dup {
				resp.Diagnostics.AddAttributeError(path.Root("items").AtMapKey(m.key).AtName("order_rank"), "Duplicate order_rank",
					fmt.Sprintf("Items %q and %q both have order_rank %d in order_group %q. Ranks must be unique inside a group.", other, m.key, m.rank, group))
				continue
			}
			byRank[m.rank] = m.key
		}
		if len(members) < 2 && complete {
			resp.Diagnostics.AddAttributeError(path.Root("items").AtMapKey(members[0].key).AtName("order_group"), "Ordered group with a single member",
				fmt.Sprintf("order_group %q has only one member (item %q). A group orders rules relative to each other, so it needs at least 2 members; check the group name for a typo.", group, members[0].key))
		}
	}
}

// ModifyPlan predicts which ordered-group members have to be moved and marks
// their id as unknown, because the FMC gives a moved rule a new id.
func (r *MzeAccessRulesResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return // destroy or create: nothing exists that could need a move
	}
	var planItems, stateItems types.Map
	if diags := req.Plan.GetAttribute(ctx, path.Root("items"), &planItems); diags.HasError() {
		resp.Diagnostics.Append(diags...)
		return
	}
	if diags := req.State.GetAttribute(ctx, path.Root("items"), &stateItems); diags.HasError() {
		resp.Diagnostics.Append(diags...)
		return
	}
	raw, diags := req.Private.GetKey(ctx, mzePositionsKey)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() || len(raw) == 0 {
		return
	}
	positions := map[string]int64{}
	if err := json.Unmarshal(raw, &positions); err != nil {
		tflog.Warn(ctx, fmt.Sprintf("fmc_mze_access_rules: ignoring unreadable rule positions in private state: %s", err))
		return
	}

	planned, _ := mzeReadOrderAttrs(planItems)
	existing, _ := mzeReadOrderAttrs(stateItems)
	groups := map[string][]helpers.OrderMember{}
	for _, key := range mzeSortedKeys(planned) {
		p := planned[key]
		if p.group.IsUnknown() || p.rank.IsUnknown() || p.group.IsNull() || p.rank.IsNull() || p.group.ValueString() == "" {
			continue
		}
		have, inState := existing[key]
		if !inState || have.id.IsNull() || have.id.IsUnknown() {
			continue // new member: it is inserted at its place, nothing to move
		}
		pos, known := positions[have.id.ValueString()]
		if !known {
			continue
		}
		groups[p.group.ValueString()] = append(groups[p.group.ValueString()], helpers.OrderMember{Key: key, Rank: p.rank.ValueInt64(), Pos: pos})
	}

	var notes []string
	for _, group := range mzeSortedKeys(groups) {
		move, _, err := helpers.OrderMoveSet(groups[group])
		if err != nil || len(move) == 0 {
			continue
		}
		for _, m := range move {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("items").AtMapKey(m.Key).AtName("id"), types.StringUnknown())...)
		}
		notes = append(notes, fmt.Sprintf("order_group %q: %s", group, helpers.OrderDescribe(move)))
	}
	if len(notes) > 0 {
		resp.Diagnostics.AddWarning("Access rules will be moved and get a new id",
			"The following ordered-group members are not in rank order on the FMC and will be moved. "+
				"The FMC assigns a new id to a moved rule, so anything that references `items[<key>].id` of these rules changes with it:\n  "+
				strings.Join(notes, "\n  "))
	}
}

// mzePlannedUnknownIds returns the keys whose id the plan left unknown.
func mzePlannedUnknownIds(ctx context.Context, plan tfsdk.Plan) (map[string]bool, diag.Diagnostics) {
	out := map[string]bool{}
	var items types.Map
	diags := plan.GetAttribute(ctx, path.Root("items"), &items)
	if diags.HasError() {
		return out, diags
	}
	attrs, _ := mzeReadOrderAttrs(items)
	for key, a := range attrs {
		if a.id.IsUnknown() {
			out[key] = true
		}
	}
	return out, diags
}

// ─── Apply-time helpers ──────────────────────────────────────────────────────

// mzeGroupsOf returns the planned members (keys) of every ordered group.
func mzeGroupsOf(plan MzeAccessRules) map[string][]string {
	groups := map[string][]string{}
	for _, key := range plan.sortedKeys() {
		if group := plan.Items[key].OrderGroup.ValueString(); group != "" {
			groups[group] = append(groups[group], key)
		}
	}
	return groups
}

func mzeHasExistingMember(members []string, current MzeAccessRules) bool {
	for _, key := range members {
		if _, exists := current.Items[key]; exists {
			return true
		}
	}
	return false
}

func mzeSortByRank(plan MzeAccessRules, keys []string) []string {
	out := append([]string(nil), keys...)
	sort.SliceStable(out, func(i, j int) bool {
		return plan.Items[out[i]].OrderRank.ValueInt64() < plan.Items[out[j]].OrderRank.ValueInt64()
	})
	return out
}

// mzeTouchedGroups returns, sorted, the groups whose order this apply can
// affect: a member is new, joined the group, changed rank, or is planned to be
// moved. Groups nobody touched are left alone (their drift is found by Read and
// turned into planned moves by ModifyPlan).
func mzeTouchedGroups(plan, current MzeAccessRules, movable map[string]bool) []string {
	touched := map[string]bool{}
	for key, want := range plan.Items {
		group := want.OrderGroup.ValueString()
		if group == "" {
			continue
		}
		have, exists := current.Items[key]
		if !exists || movable[key] ||
			have.OrderGroup.ValueString() != group ||
			have.OrderRank.ValueInt64() != want.OrderRank.ValueInt64() {
			touched[group] = true
		}
	}
	return mzeSortedKeys(touched)
}

// mzeGroupPlan is the placement state of one group during an apply.
type mzeGroupPlan struct {
	placed []helpers.OrderMember // members that are in rank order, sorted by rank
	move   []helpers.OrderMember // existing members that must be moved
}

// position reads a rule's current ruleIndex.
func (r *MzeAccessRulesResource) position(ctx context.Context, data MzeAccessRules, key, id string) (int64, error) {
	rule, found, err := r.getRule(ctx, data, id)
	if err != nil {
		return 0, fmt.Errorf("key %q: failed to read the position of access rule %s: %w", key, id, err)
	}
	if !found {
		return 0, fmt.Errorf("key %q: access rule %s no longer exists on the FMC; run terraform plan again", key, id)
	}
	index := rule.Get("metadata.ruleIndex")
	if !index.Exists() {
		return 0, fmt.Errorf("key %q: the FMC returned no ruleIndex for access rule %s", key, id)
	}
	return index.Int(), nil
}

// mzeMaxOrderReads is how many times the positions of a group are read while
// waiting for two consecutive reads to agree.
const mzeMaxOrderReads = 6

// groupMembers reads the current position of every member of a group that
// exists on the FMC.
//
// There is no call that returns the ruleIndex of several rules atomically, and
// the policy is shared: when another writer adds or removes a rule between two
// of our GETs, the indexes read before and after are not comparable and can
// make an ordered group look inverted. The positions are therefore read until
// two consecutive rounds return exactly the same indexes.
func (r *MzeAccessRulesResource) groupMembers(ctx context.Context, plan MzeAccessRules, group string, members []string, work map[string]MzeAccessRulesItem, canMove func(string) bool) ([]helpers.OrderMember, error) {
	var existing []string
	for _, key := range members {
		if _, exists := work[key]; exists {
			existing = append(existing, key)
		}
	}
	if len(existing) == 0 {
		return nil, nil
	}
	readRound := func() ([]int64, error) {
		round := make([]int64, len(existing))
		for i, key := range existing {
			pos, err := r.position(ctx, plan, key, work[key].Id.ValueString())
			if err != nil {
				return nil, err
			}
			round[i] = pos
		}
		return round, nil
	}

	previous, err := readRound()
	if err != nil {
		return nil, err
	}
	for read := 2; ; read++ {
		current, err := readRound()
		if err != nil {
			return nil, err
		}
		if slices.Equal(previous, current) {
			break
		}
		if read >= mzeMaxOrderReads {
			return nil, fmt.Errorf("ordered group %q: could not read a stable order of its rules in %d attempts, because the Access Control Policy is being changed by another writer. "+
				"Serialize writes to this policy and apply again. Members: %s", group, mzeMaxOrderReads, strings.Join(existing, ", "))
		}
		tflog.Debug(ctx, fmt.Sprintf("ordered group %q: rule indexes changed while reading them; reading again", group))
		previous = current
	}

	out := make([]helpers.OrderMember, len(existing))
	for i, key := range existing {
		out[i] = helpers.OrderMember{Key: key, Rank: plan.Items[key].OrderRank.ValueInt64(), Pos: previous[i], Fixed: !canMove(key)}
	}
	return out, nil
}

func mzeNames(plan MzeAccessRules, members []helpers.OrderMember) string {
	parts := make([]string, len(members))
	for i, m := range members {
		parts[i] = fmt.Sprintf("%q (key %q, rank %d)", plan.Items[m.Key].Name.ValueString(), m.Key, m.Rank)
	}
	return strings.Join(parts, ", ")
}

// planGroup works out which existing members of a group stay and which move.
func (r *MzeAccessRulesResource) planGroup(ctx context.Context, plan MzeAccessRules, group string, members []string, work map[string]MzeAccessRulesItem, canMove func(string) bool) (*mzeGroupPlan, error) {
	existing, err := r.groupMembers(ctx, plan, group, members, work, canMove)
	if err != nil {
		return nil, err
	}
	move, keep, err := helpers.OrderMoveSet(existing)
	if err != nil {
		return nil, fmt.Errorf("ordered group %q changed on the FMC after the plan was made: %s, and the plan did not include moving them "+
			"(a move gives the rule a new id). Nothing was moved. Run terraform plan again; it will show the move. Members: %s",
			group, err, mzeNames(plan, existing))
	}
	return &mzeGroupPlan{placed: keep, move: move}, nil
}

// anchorPosition returns the positional query parameter that puts a member
// with the given rank at its place: directly before the placed member with the
// next higher rank, else directly after the one with the next lower rank. The
// anchor's ruleIndex is read right now, because other writers shift indexes.
func (r *MzeAccessRulesResource) anchorPosition(ctx context.Context, plan MzeAccessRules, gp *mzeGroupPlan, rank int64, work map[string]MzeAccessRulesItem) (string, error) {
	anchor, before, ok := helpers.OrderAnchor(gp.placed, rank)
	if !ok {
		return "", nil // nothing to be relative to: append
	}
	index, err := r.position(ctx, plan, anchor.Key, work[anchor.Key].Id.ValueString())
	if err != nil {
		return "", err
	}
	if before {
		return fmt.Sprintf("&insertBefore=%d", index), nil
	}
	return fmt.Sprintf("&insertAfter=%d", index), nil
}

// placeNew creates a new member of a group that already has members.
func (r *MzeAccessRulesResource) placeNew(ctx context.Context, plan MzeAccessRules, group, key string, gp *mzeGroupPlan, work map[string]MzeAccessRulesItem, created map[string]bool, diags *diag.Diagnostics) error {
	rank := plan.Items[key].OrderRank.ValueInt64()
	position, err := r.anchorPosition(ctx, plan, gp, rank, work)
	if err != nil {
		return fmt.Errorf("ordered group %q: %w", group, err)
	}
	if err := r.createRules(ctx, plan, []string{key}, position, work, created, diags); err != nil {
		return fmt.Errorf("ordered group %q: %w", group, err)
	}
	gp.placed = helpers.OrderInsert(gp.placed, helpers.OrderMember{Key: key, Rank: rank})
	return nil
}

// moveRule moves an existing member to its place with one bulk PUT. The same
// call also writes the planned content. The FMC answers with the rule's new id.
func (r *MzeAccessRulesResource) moveRule(ctx context.Context, plan MzeAccessRules, group, key string, gp *mzeGroupPlan, work map[string]MzeAccessRulesItem) error {
	want := plan.Items[key]
	have := work[key]
	oldID := have.Id.ValueString()
	want.Id = have.Id
	if want.VariableSetId.IsUnknown() {
		want.VariableSetId = have.VariableSetId
	}
	position, err := r.anchorPosition(ctx, plan, gp, want.OrderRank.ValueInt64(), work)
	if err != nil {
		return fmt.Errorf("ordered group %q: %w", group, err)
	}
	if position == "" {
		return fmt.Errorf("ordered group %q: no member is in place to move access rule %q (key %q) relative to; this is a bug in the provider", group, want.Name.ValueString(), key)
	}
	putURL := plan.getPath() + "?bulk=true" + plan.placement() + position
	res, err := helpers.RetryOnParallelLock(ctx, func() (gjson.Result, error) {
		return r.client.Put(putURL, "["+want.ruleBody(ctx, true)+"]", plan.reqMods()...)
	})
	if err != nil {
		return fmt.Errorf("ordered group %q: failed to move access rule %q (key %q, id %s): %s, %s", group, want.Name.ValueString(), key, oldID, err, res.String())
	}
	newID := res.Get("items.0.id").String()
	if newID == "" {
		return fmt.Errorf("ordered group %q: the FMC moved access rule %q (key %q, old id %s) but returned no new id; run terraform plan again", group, want.Name.ValueString(), key, oldID)
	}
	want.Id = types.StringValue(newID)
	work[key] = want
	tflog.Info(ctx, fmt.Sprintf("ordered group %q: moved access rule %q (key %q): id %s -> %s", group, want.Name.ValueString(), key, oldID, newID))
	gp.placed = helpers.OrderInsert(gp.placed, helpers.OrderMember{Key: key, Rank: want.OrderRank.ValueInt64()})
	return nil
}

// verifyGroups re-reads the positions of every touched group after the apply
// and re-places members that ended up out of order (another writer shifted the
// indexes between our read and our write). Only members that may be moved are
// re-placed; if the order cannot be restored the apply fails, naming the group
// and its rules.
func (r *MzeAccessRulesResource) verifyGroups(ctx context.Context, plan MzeAccessRules, touched []string, groups map[string][]string, work map[string]MzeAccessRulesItem, canMove func(string) bool) error {
	for attempt := 1; ; attempt++ {
		repaired := false
		for _, group := range touched {
			members, err := r.groupMembers(ctx, plan, group, groups[group], work, canMove)
			if err != nil {
				return err
			}
			move, keep, err := helpers.OrderMoveSet(members)
			if err != nil {
				return fmt.Errorf("ordered group %q is out of order on the FMC and cannot be repaired in this apply: %s, and the plan did not include moving them. "+
					"Run terraform plan again; it will show the move. Members: %s", group, err, mzeNames(plan, members))
			}
			if len(move) == 0 {
				continue
			}
			if attempt > mzeMaxOrderRepairs {
				sort.SliceStable(members, func(i, j int) bool { return members[i].Pos < members[j].Pos })
				return fmt.Errorf("ordered group %q is still out of order after %d attempts to re-place its members; another writer keeps changing the policy. "+
					"Current order on the FMC, top to bottom: %s. Serialize writes to this Access Control Policy and apply again",
					group, mzeMaxOrderRepairs, mzeNames(plan, members))
			}
			tflog.Warn(ctx, fmt.Sprintf("ordered group %q is out of order after the apply (attempt %d); re-placing %s", group, attempt, mzeNames(plan, move)))
			gp := &mzeGroupPlan{placed: keep}
			for _, member := range move {
				if err := r.moveRule(ctx, plan, group, member.Key, gp, work); err != nil {
					return err
				}
			}
			repaired = true
		}
		if !repaired {
			return nil
		}
	}
}

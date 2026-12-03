// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// SPDX-License-Identifier: MPL-2.0

// This file is part of the mechanize-dk fork of terraform-provider-fmc and
// has no upstream counterpart. See PATCHES.md "Patch 14".
//
// fmc_mze_access_rules manages one tenant's access rules in a shared Access
// Control Policy. Unlike upstream fmc_access_rules (an ordered list that is
// deleted and re-created on every change), items are a map keyed by a
// caller-chosen key: a change touches only the rules that changed and rule ids
// are kept. Relative order is guaranteed only inside an "ordered group"
// (order_group / order_rank) — see resource_fmc_mze_access_rules_order.go.
//
// The per-rule attributes, JSON encoding and decoding are reused from the
// generated fmc_access_rules model (AccessRulesItems, toBody, fromBody,
// fromBodyPartial), so an upstream sync that adds a rule attribute is picked up
// here without further work.

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/CiscoDevNet/terraform-provider-fmc/internal/provider/helpers"
	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/netascode/go-fmc"
	"github.com/tidwall/gjson"
)

// ─── Model ───────────────────────────────────────────────────────────────────

type MzeAccessRules struct {
	Id                    types.String                  `tfsdk:"id"`
	Domain                types.String                  `tfsdk:"domain"`
	AccessControlPolicyId types.String                  `tfsdk:"access_control_policy_id"`
	CategoryName          types.String                  `tfsdk:"category_name"`
	Section               types.String                  `tfsdk:"section"`
	Items                 map[string]MzeAccessRulesItem `tfsdk:"items"`
}

// MzeAccessRulesItem is an fmc_access_rules item plus the ordering attributes.
type MzeAccessRulesItem struct {
	AccessRulesItems
	OrderGroup types.String `tfsdk:"order_group"`
	OrderRank  types.Int64  `tfsdk:"order_rank"`
}

func (data MzeAccessRules) getPath() string {
	return AccessRules{AccessControlPolicyId: data.AccessControlPolicyId}.getPath()
}

// placement returns the query parameters that put a rule into this resource's
// category or section.
func (data MzeAccessRules) placement() string {
	if c := data.CategoryName.ValueString(); c != "" {
		return "&category=" + url.QueryEscape(c)
	}
	if s := data.Section.ValueString(); s != "" {
		return "&section=" + url.QueryEscape(s)
	}
	return ""
}

func (data MzeAccessRules) reqMods() []func(*fmc.Req) {
	if !data.Domain.IsNull() && data.Domain.ValueString() != "" {
		return []func(*fmc.Req){fmc.DomainName(data.Domain.ValueString())}
	}
	return nil
}

func (data MzeAccessRules) sortedKeys() []string {
	keys := make([]string, 0, len(data.Items))
	for k := range data.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ruleBody renders one rule as the JSON the FMC expects. Values that are still
// unknown (computed attributes of a rule that does not exist yet) are left out.
func (it MzeAccessRulesItem) ruleBody(ctx context.Context, withID bool) string {
	in := it.AccessRulesItems
	if in.VariableSetId.IsUnknown() {
		in.VariableSetId = types.StringNull()
	}
	if !withID || in.Id.IsUnknown() {
		in.Id = types.StringNull()
	}
	body := AccessRules{Items: []AccessRulesItems{in}}.toBody(ctx, AccessRules{})
	return gjson.Get(body, "items.0").Raw
}

// contentKey is ruleBody without the id and with every JSON array sorted, so
// two items compare equal when they describe the same rule regardless of the
// order Terraform happens to hold set elements in.
func (it MzeAccessRulesItem) contentKey(ctx context.Context) string {
	var v any
	if err := json.Unmarshal([]byte(it.ruleBody(ctx, false)), &v); err != nil {
		return it.ruleBody(ctx, false)
	}
	out, err := json.Marshal(canonicalJSON(v))
	if err != nil {
		return it.ruleBody(ctx, false)
	}
	return string(out)
}

func canonicalJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = canonicalJSON(e)
		}
		return t
	case []any:
		keyed := make([]struct {
			key string
			val any
		}, len(t))
		for i, e := range t {
			c := canonicalJSON(e)
			b, _ := json.Marshal(c)
			keyed[i].key, keyed[i].val = string(b), c
		}
		sort.Slice(keyed, func(i, j int) bool { return keyed[i].key < keyed[j].key })
		for i := range keyed {
			t[i] = keyed[i].val
		}
		return t
	default:
		return v
	}
}

// applyResponse fills the computed attributes from the rule the FMC returned.
func (it *MzeAccessRulesItem) applyResponse(res gjson.Result) {
	it.Id = types.StringValue(res.Get("id").String())
	if it.VariableSetId.IsUnknown() {
		if v := res.Get("variableSet.id"); v.Exists() {
			it.VariableSetId = types.StringValue(v.String())
		} else {
			it.VariableSetId = types.StringNull()
		}
	}
}

// fromRule refreshes the item from a rule read from the FMC.
//
// full=false (normal refresh) only refreshes what the item already manages,
// exactly like fmc_access_rules, so values the FMC adds on its own never show
// up as a diff. full=true (first read after import) takes everything the FMC
// returns.
func (it *MzeAccessRulesItem) fromRule(ctx context.Context, rule gjson.Result, full bool) {
	wrapped := gjson.Parse(`{"items":[` + rule.Raw + `]}`)
	if full {
		var w AccessRules
		w.fromBody(ctx, wrapped)
		if len(w.Items) != 1 {
			return
		}
		// "description" is write-only on the FMC (never returned), so keep
		// whatever the import id supplied.
		w.Items[0].Description = it.Description
		it.AccessRulesItems = w.Items[0]
		return
	}
	prevVariableSet := it.VariableSetId
	w := AccessRules{Items: []AccessRulesItems{it.AccessRulesItems}}
	w.fromBodyPartial(ctx, wrapped)
	if len(w.Items) != 1 {
		return
	}
	it.AccessRulesItems = w.Items[0]
	// variable_set_id is Optional+Computed here: the FMC assigns a default
	// variable set to every rule. Track what the FMC has, also when the state
	// value was null (fromBodyPartial would keep it null).
	if v := rule.Get("variableSet.id"); v.Exists() {
		it.VariableSetId = types.StringValue(v.String())
	} else if !prevVariableSet.IsNull() {
		it.VariableSetId = types.StringNull()
	}
}

// ─── Resource type + framework boilerplate ───────────────────────────────────

var (
	_ resource.Resource                     = &MzeAccessRulesResource{}
	_ resource.ResourceWithImportState      = &MzeAccessRulesResource{}
	_ resource.ResourceWithModifyPlan       = &MzeAccessRulesResource{}
	_ resource.ResourceWithValidateConfig   = &MzeAccessRulesResource{}
	_ resource.ResourceWithConfigValidators = &MzeAccessRulesResource{}
)

func NewMzeAccessRulesResource() resource.Resource { return &MzeAccessRulesResource{} }

type MzeAccessRulesResource struct{ client *fmc.Client }

func (r *MzeAccessRulesResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_mze_access_rules"
}

func (r *MzeAccessRulesResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	r.client = req.ProviderData.(*FmcProviderData).Client
}

func (r *MzeAccessRulesResource) ConfigValidators(_ context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.Conflicting(path.MatchRoot("category_name"), path.MatchRoot("section")),
	}
}

func (r *MzeAccessRulesResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	// Reuse the generated fmc_access_rules schema for the top-level attributes
	// and for every rule attribute.
	var up resource.SchemaResponse
	(&AccessRulesResource{}).Schema(ctx, resource.SchemaRequest{}, &up)
	upItems, ok := up.Schema.Attributes["items"].(schema.ListNestedAttribute)
	if !ok {
		resp.Diagnostics.AddError("Provider schema error",
			"fmc_mze_access_rules builds its schema from fmc_access_rules, whose `items` attribute is no longer a nested list. "+
				"This is a bug in the provider; please report it.")
		return
	}

	item := make(map[string]schema.Attribute, len(upItems.NestedObject.Attributes)+2)
	for name, attribute := range upItems.NestedObject.Attributes {
		item[name] = attribute
	}
	item["id"] = schema.StringAttribute{
		MarkdownDescription: "Id of the Access Rule. It is kept across every operation except a re-create of the rule and a move of an `order_group` member (the FMC gives a moved rule a new id).",
		Computed:            true,
		// UseStateForUnknown would plan `null` for a key that is new in an
		// existing resource (the framework only checks that the resource has
		// state), so use the variant that keeps a new key's id unknown.
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
	}
	variableSetDescription := "Id of the variable set."
	if upVariableSet, found := item["variable_set_id"]; found {
		variableSetDescription = upVariableSet.GetMarkdownDescription()
	}
	item["variable_set_id"] = schema.StringAttribute{
		MarkdownDescription: variableSetDescription + " When not configured, the value the FMC assigns (its default variable set) is kept in state.",
		Optional:            true,
		Computed:            true,
		PlanModifiers:       []planmodifier.String{mzeUseItemStateForUnknown{}},
	}
	item["order_group"] = schema.StringAttribute{
		MarkdownDescription: "Name of an ordered group. Rules that share an `order_group` are kept in ascending `order_rank` order relative to each other. " +
			"They do not have to be adjacent, and nothing is guaranteed about their position relative to any other rule. Requires `order_rank`; a group needs at least 2 members.",
		Optional: true,
	}
	item["order_rank"] = schema.Int64Attribute{
		MarkdownDescription: "Rank of the rule inside its `order_group`. A lower rank sits higher up in the policy and is matched first. Must be unique inside the group.",
		Optional:            true,
	}

	resp.Schema = schema.Schema{
		MarkdownDescription: helpers.NewAttributeDescription(
			"Manages a set of Access Rules in one category (or section) of an Access Control Policy in bulk, keyed by a caller-chosen key. " +
				"Intended for one tenant's rules in a policy shared with other tenants.\n " +
				"A change only touches the rules that changed: new keys are created, changed keys are updated in place (the rule id is kept, also on rename) and removed keys are deleted last. " +
				"The order of rules is not managed, except inside an `order_group`.\n " +
				"Only rules whose ids are in this resource's state are ever read, changed, moved or deleted.\n " +
				"Requires FMC " + helpers.MinFMCVersion + " or newer.").String,
		Attributes: map[string]schema.Attribute{
			"id":                       up.Schema.Attributes["id"],
			"domain":                   up.Schema.Attributes["domain"],
			"access_control_policy_id": up.Schema.Attributes["access_control_policy_id"],
			"category_name":            up.Schema.Attributes["category_name"],
			"section":                  up.Schema.Attributes["section"],
			"items": schema.MapNestedAttribute{
				MarkdownDescription: "Map of Access Rules. The map key is a stable identifier chosen by the caller; it is never sent to the FMC.",
				Optional:            true,
				NestedObject:        schema.NestedAttributeObject{Attributes: item},
			},
		},
	}
}

// mzeUseItemStateForUnknown keeps the state value of an Optional+Computed rule
// attribute when it is not configured — including a null state value — as long
// as the rule itself already exists in state. For a rule that is new the value
// stays unknown.
type mzeUseItemStateForUnknown struct{}

func (mzeUseItemStateForUnknown) Description(_ context.Context) string {
	return "Keeps the value assigned by the FMC when the attribute is not configured."
}

func (m mzeUseItemStateForUnknown) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (mzeUseItemStateForUnknown) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || !req.PlanValue.IsUnknown() || req.ConfigValue.IsUnknown() {
		return
	}
	var id types.String
	if diags := req.State.GetAttribute(ctx, req.Path.ParentPath().AtName("id"), &id); diags.HasError() {
		return // the rule is not in state
	}
	if id.IsNull() || id.IsUnknown() {
		return
	}
	resp.PlanValue = req.StateValue
}

// mzeListAllThreshold is the number of rules the name filter may miss before
// Read lists the whole policy instead of fetching them one by one.
const mzeListAllThreshold = 20

// ─── Read ────────────────────────────────────────────────────────────────────

func (r *MzeAccessRulesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state MzeAccessRules
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	importing, diags := helpers.IsFlagImporting(ctx, req)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}

	tflog.Debug(ctx, fmt.Sprintf("%s: Beginning Read", state.Id.ValueString()))
	rules, err := r.fetchRules(ctx, state)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Failed to read access rules (GET): %s", err))
		return
	}

	positions := make(map[string]int64, len(state.Items))
	for _, key := range state.sortedKeys() {
		item := state.Items[key]
		rule, found := rules[key]
		if !found {
			// Gone from the FMC: drop it, so the next plan re-creates the key.
			tflog.Warn(ctx, fmt.Sprintf("access rule %q (key %q, id %s) no longer exists on the FMC; removing it from state",
				item.Name.ValueString(), key, item.Id.ValueString()))
			if importing {
				resp.Diagnostics.AddWarning("Access rule not found",
					fmt.Sprintf("Key %q: no access rule with id %s exists in the policy. It was not imported.", key, item.Id.ValueString()))
			}
			delete(state.Items, key)
			continue
		}
		if importing {
			if problem := state.wrongPlace(rule); problem != "" {
				resp.Diagnostics.AddError("Access rule is in the wrong place",
					fmt.Sprintf("Key %q: access rule %q (id %s) %s.", key, rule.Get("name").String(), item.Id.ValueString(), problem))
				return
			}
		}
		item.fromRule(ctx, rule, importing)
		item.Id = types.StringValue(rule.Get("id").String())
		state.Items[key] = item
		positions[item.Id.ValueString()] = rule.Get("metadata.ruleIndex").Int()
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	resp.Diagnostics.Append(mzeSetPositions(ctx, resp.Private, positions)...)
	helpers.SetFlagImporting(ctx, false, resp.Private, &resp.Diagnostics)
	tflog.Debug(ctx, fmt.Sprintf("%s: Read finished successfully", state.Id.ValueString()))
}

// wrongPlace reports why a rule does not belong to this resource's category or
// section, or "" when it does.
func (data MzeAccessRules) wrongPlace(rule gjson.Result) string {
	if c := data.CategoryName.ValueString(); c != "" {
		if got := rule.Get("metadata.category").String(); got != c {
			return fmt.Sprintf("is in category %q, not in %q", got, c)
		}
		return ""
	}
	if s := data.Section.ValueString(); s != "" {
		if got := rule.Get("metadata.section").String(); !strings.EqualFold(got, s) {
			return fmt.Sprintf("is in section %q, not in %q", got, s)
		}
	}
	return ""
}

// fetchRules reads every rule in state and returns them by item key.
//
// Rules are fetched in batches with the name filter (as fmc_access_rules does:
// 250 names or ~2500 characters per GET). The filter does substring matching,
// so a batch can return rules that are not ours, or the same rule twice across
// batches; matching the result by id takes care of both (cf. mechanize-dk:patch10
// in fmc_access_rules). A name the filter syntax cannot express is asked for by
// its safe prefix (see mzeFilterToken). A rule that the filter did not return —
// renamed on the FMC, no usable prefix, or not yet in the filter's index (it
// lags about 5 seconds behind writes) — is fetched by id.
//
// When the id no longer exists, the rule may still be there: the FMC gives a
// rule a new id when it is moved (GUI or API). A rule with the item's exact
// name, in this resource's category/section, is therefore taken to be the same
// rule under its new id. Only when that fails too is the key reported as gone.
func (r *MzeAccessRulesResource) fetchRules(ctx context.Context, state MzeAccessRules) (map[string]gjson.Result, error) {
	reqMods := state.reqMods()
	wanted := make(map[string]bool, len(state.Items))
	var batches []string
	var names strings.Builder
	tokens := map[string]bool{}
	count := 0
	for _, key := range state.sortedKeys() {
		item := state.Items[key]
		wanted[item.Id.ValueString()] = true
		token := mzeFilterToken(item.Name.ValueString())
		if token == "" || tokens[token] {
			continue // no usable token (fetched by id below), or already asked for
		}
		tokens[token] = true
		if names.Len() > 0 {
			names.WriteString(",")
		}
		names.WriteString(token)
		count++
		if names.Len() >= 2500 || count%250 == 0 {
			batches = append(batches, names.String())
			names.Reset()
			count = 0
		}
	}
	if names.Len() > 0 {
		batches = append(batches, names.String())
	}

	byID := make(map[string]gjson.Result, len(wanted))
	byName := map[string]gjson.Result{} // rules that are not (or no longer) known by id
	collect := func(rule gjson.Result) {
		if id := rule.Get("id").String(); wanted[id] {
			byID[id] = rule
		} else {
			byName[rule.Get("name").String()] = rule
		}
	}
	for _, batch := range batches {
		for offset := 0; ; offset += 1000 {
			urlPath := fmt.Sprintf("%s?expanded=true&limit=1000&offset=%d&filter=name:%s", state.getPath(), offset, url.QueryEscape(batch))
			res, err := r.client.Get(urlPath, reqMods...)
			if err != nil {
				return nil, fmt.Errorf("%s, %s", err, res.String())
			}
			items := res.Get("items").Array()
			for _, rule := range items {
				collect(rule)
			}
			if len(items) < 1000 {
				break
			}
		}
	}

	// Many rules the filter did not return (typically the first read after an
	// import, when no name is known yet): one paginated listing of the policy
	// is cheaper than a GET per rule, and what it does not contain is gone.
	listedAll := false
	if missing := len(wanted) - len(byID); missing > mzeListAllThreshold {
		all, err := r.listAllByName(ctx, state)
		if err != nil {
			return nil, err
		}
		for _, rule := range all {
			collect(rule)
		}
		listedAll = true
	}

	out := make(map[string]gjson.Result, len(state.Items))
	for _, key := range state.sortedKeys() {
		item := state.Items[key]
		id := item.Id.ValueString()
		if rule, found := byID[id]; found {
			out[key] = rule
			continue
		}
		if id != "" && !listedAll {
			rule, found, err := r.getRule(ctx, state, id)
			if err != nil {
				return nil, err
			}
			if found {
				out[key] = rule
				continue
			}
		}
		// The id is gone. Same name, same place => the same rule, moved.
		if name := item.Name.ValueString(); name != "" {
			if rule, found := byName[name]; found && state.wrongPlace(rule) == "" {
				tflog.Warn(ctx, fmt.Sprintf("access rule %q (key %q): id %s no longer exists, but a rule with this name exists as id %s; "+
					"taking it to be the same rule, moved on the FMC", name, key, id, rule.Get("id").String()))
				out[key] = rule
				delete(byName, name)
			}
		}
	}
	return out, nil
}

// mzeFilterToken returns what to search for with the FMC's `filter=name:` to
// find a rule by name: the name itself when it only has "safe" characters,
// otherwise its prefix up to the first unsafe one.
//
// Verified on FMC 10.1.1:
//   - with several comma-separated values the filter is a case-insensitive
//     PREFIX match per value (a single value matches anywhere in the name), so
//     a prefix finds the rule — together with other rules sharing the prefix,
//     which the caller discards by id;
//   - a value containing '>', '<' or ':' is rejected with HTTP 400 ("filter is
//     mandatory query parameter for rules"); ',' and ';' are the filter's own
//     separators.
//
// Only letters, digits, space and . _ - ( ) are treated as safe. A token
// shorter than 3 characters is not used (too unselective); such a rule is
// fetched by id.
func mzeFilterToken(name string) string {
	end := len(name)
	for i := 0; i < len(name); i++ {
		c := name[i]
		safe := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == ' ' || c == '.' || c == '_' || c == '-' || c == '(' || c == ')'
		if !safe {
			end = i
			break
		}
	}
	token := strings.TrimRight(name[:end], " ")
	if len(token) < 3 || strings.HasPrefix(token, " ") {
		return ""
	}
	return token
}

// getRule reads one rule by id. found is false when the FMC answers 404.
func (r *MzeAccessRulesResource) getRule(_ context.Context, data MzeAccessRules, id string) (rule gjson.Result, found bool, err error) {
	res, err := r.client.Get(data.getPath()+"/"+url.PathEscape(id), data.reqMods()...)
	if err != nil {
		if strings.Contains(err.Error(), "StatusCode 404") {
			return gjson.Result{}, false, nil
		}
		return gjson.Result{}, false, fmt.Errorf("%s, %s", err, res.String())
	}
	return res, true, nil
}

// ─── Create ──────────────────────────────────────────────────────────────────

func (r *MzeAccessRulesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan MzeAccessRules
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.Id = types.StringValue(uuid.NewString())
	tflog.Debug(ctx, fmt.Sprintf("%s: Beginning Create", plan.Id.ValueString()))

	// Nothing exists yet, so the "current" side of the reconcile is empty.
	current := plan
	current.Items = map[string]MzeAccessRulesItem{}
	work, err := r.reconcile(ctx, plan, current, nil, &resp.Diagnostics)
	if err != nil {
		// State is deliberately not saved: Terraform would taint the resource
		// and replace it (deleting every rule) on the next apply. Without state
		// the next apply creates again, and the rules that already exist are
		// adopted by name.
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf(
			"Failed to create access rules: %s\n\nRules that were already created stay on the FMC; the next apply adopts them by name.", err))
		return
	}
	plan.Items = work
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	helpers.SetFlagImporting(ctx, false, resp.Private, &resp.Diagnostics)
	tflog.Debug(ctx, fmt.Sprintf("%s: Create finished successfully", plan.Id.ValueString()))
}

// ─── Update ──────────────────────────────────────────────────────────────────

func (r *MzeAccessRulesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state MzeAccessRules
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A member may only be moved when the plan left its id unknown; collect
	// those before the plan is turned into concrete values.
	movable, diags := mzePlannedUnknownIds(ctx, req.Plan)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}
	tflog.Debug(ctx, fmt.Sprintf("%s: Beginning Update", plan.Id.ValueString()))

	work, err := r.reconcile(ctx, plan, state, movable, &resp.Diagnostics)
	// Whatever happened, state must describe what is on the FMC now: `work`
	// holds the created ids, the updated rules and the rules not yet deleted.
	plan.Items = work
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Failed to update access rules: %s", err))
		return
	}
	tflog.Debug(ctx, fmt.Sprintf("%s: Update finished successfully", plan.Id.ValueString()))
}

// reconcile brings the FMC from `current` (what exists; ids known) to `plan`,
// in this order: create new keys (ordered-group members at their place), move
// ordered-group members, PUT changed keys, delete removed keys, verify the
// order of every touched group.
//
// Deletes come last, so a failure part-way leaves extra rules, never missing
// ones. The returned map always describes what exists on the FMC — also when an
// error is returned.
//
// movable holds the keys of existing rules whose id the plan left unknown; nil
// means every rule may be moved (Create).
func (r *MzeAccessRulesResource) reconcile(ctx context.Context, plan, current MzeAccessRules, movable map[string]bool, diags *diag.Diagnostics) (map[string]MzeAccessRulesItem, error) {
	work := make(map[string]MzeAccessRulesItem, len(plan.Items))
	for key, item := range current.Items {
		work[key] = item
	}
	created := map[string]bool{}
	canMove := func(key string) bool { return movable == nil || movable[key] || created[key] }

	var newKeys, removedKeys, commonKeys []string
	for _, key := range plan.sortedKeys() {
		if _, exists := current.Items[key]; exists {
			commonKeys = append(commonKeys, key)
		} else {
			newKeys = append(newKeys, key)
		}
	}
	for _, key := range current.sortedKeys() {
		if _, kept := plan.Items[key]; !kept {
			removedKeys = append(removedKeys, key)
		}
	}

	groups := mzeGroupsOf(plan)
	touched := mzeTouchedGroups(plan, current, movable)

	// The mutex keeps a multi-chunk create, and the "read index, then place"
	// pairs, from interleaving with other fmc_access_rules/fmc_mze_access_rules
	// instances in this provider process.
	accessRulesCreateMu.Lock()
	defer accessRulesCreateMu.Unlock()

	// 1. Create. Ungrouped rules and groups that are entirely new are appended
	//    in one bulk stream (a group's members in rank order); a new member of
	//    a group that already has members is inserted at its place.
	var appendKeys []string
	insertKeys := map[string][]string{}
	for _, key := range newKeys {
		group := plan.Items[key].OrderGroup.ValueString()
		if group != "" && mzeHasExistingMember(groups[group], current) {
			insertKeys[group] = append(insertKeys[group], key)
			continue
		}
		appendKeys = append(appendKeys, key)
	}
	sort.SliceStable(appendKeys, func(i, j int) bool {
		a, b := plan.Items[appendKeys[i]], plan.Items[appendKeys[j]]
		if a.OrderGroup.ValueString() != b.OrderGroup.ValueString() {
			return a.OrderGroup.ValueString() < b.OrderGroup.ValueString()
		}
		return a.OrderRank.ValueInt64() < b.OrderRank.ValueInt64()
	})
	if err := r.createRules(ctx, plan, appendKeys, "", work, created, diags); err != nil {
		return work, err
	}

	// 1b + 2. Per touched group: insert new members, then move the members
	// that break the order. Every step places a rule relative to members that
	// are already in order, so a failure never leaves a group inverted that
	// was in order before.
	pending := map[string]*mzeGroupPlan{}
	for _, group := range touched {
		gp, err := r.planGroup(ctx, plan, group, groups[group], work, canMove)
		if err != nil {
			return work, err
		}
		pending[group] = gp
		for _, key := range mzeSortByRank(plan, insertKeys[group]) {
			if err := r.placeNew(ctx, plan, group, key, gp, work, created, diags); err != nil {
				return work, err
			}
		}
	}
	moved := map[string]bool{}
	for _, group := range touched {
		gp := pending[group]
		for _, member := range gp.move {
			if err := r.moveRule(ctx, plan, group, member.Key, gp, work); err != nil {
				return work, err
			}
			moved[member.Key] = true
		}
	}

	// 3. PUT the changed keys, one by one. The id is kept; a changed name is a
	//    rename in place. A moved rule already carries its new content.
	for _, key := range commonKeys {
		want := plan.Items[key]
		have := work[key]
		want.Id = have.Id
		if want.VariableSetId.IsUnknown() {
			want.VariableSetId = have.VariableSetId
		}
		if moved[key] || created[key] {
			continue
		}
		if want.contentKey(ctx) == have.contentKey(ctx) {
			work[key] = want // only non-FMC attributes (order_group/order_rank) may differ
			continue
		}
		id := have.Id.ValueString()
		res, err := helpers.RetryOnParallelLock(ctx, func() (gjson.Result, error) {
			return r.client.Put(plan.getPath()+"/"+url.PathEscape(id), want.ruleBody(ctx, true), plan.reqMods()...)
		})
		if err != nil {
			return work, fmt.Errorf("key %q: failed to update access rule %q (id %s): %s, %s", key, want.Name.ValueString(), id, err, res.String())
		}
		work[key] = want
	}

	// 4. Delete the removed keys, last.
	if err := r.deleteRules(ctx, current, removedKeys, work); err != nil {
		return work, err
	}

	// 5. Verify: the policy is shared, so other writers can shift rule indexes
	//    between our index read and our positional write.
	if err := r.verifyGroups(ctx, plan, touched, groups, work, canMove); err != nil {
		return work, err
	}
	return work, nil
}

// createRules bulk-POSTs the given keys in order (appended to the category, or
// at `position`, e.g. "&insertBefore=7"), records the new ids in work, and
// adopts rules that already exist.
func (r *MzeAccessRulesResource) createRules(ctx context.Context, plan MzeAccessRules, keys []string, position string, work map[string]MzeAccessRulesItem, created map[string]bool, diags *diag.Diagnostics) error {
	for start := 0; start < len(keys); start += bulkSizeCreate {
		chunk := keys[start:min(start+bulkSizeCreate, len(keys))]
		err := r.postChunk(ctx, plan, chunk, position, work, created)
		if err == nil {
			continue
		}
		if !mzeIsConflict(err) {
			return err
		}
		// The bulk POST is all-or-nothing: one existing name fails the whole
		// chunk. Adopt the rules that exist, then create the rest.
		tflog.Debug(ctx, "access rules bulk create conflict; adopting existing rules by name")
		remaining, adoptErr := r.adoptExisting(ctx, plan, chunk, work, created, diags)
		if adoptErr != nil {
			return adoptErr
		}
		if len(remaining) == len(chunk) {
			return fmt.Errorf("the FMC reported a name conflict but none of the %d rules could be found by name: %w", len(chunk), err)
		}
		if len(remaining) > 0 {
			if err := r.postChunk(ctx, plan, remaining, position, work, created); err != nil {
				return err
			}
		}
	}
	return nil
}

type mzeConflictError struct{ err error }

func (e mzeConflictError) Error() string { return e.err.Error() }
func (e mzeConflictError) Unwrap() error { return e.err }

func mzeIsConflict(err error) bool {
	_, ok := err.(mzeConflictError)
	return ok
}

func (r *MzeAccessRulesResource) postChunk(ctx context.Context, plan MzeAccessRules, keys []string, position string, work map[string]MzeAccessRulesItem, created map[string]bool) error {
	if len(keys) == 0 {
		return nil
	}
	var body strings.Builder
	body.WriteString("[")
	for i, key := range keys {
		if i > 0 {
			body.WriteString(",")
		}
		body.WriteString(plan.Items[key].ruleBody(ctx, false))
	}
	body.WriteString("]")

	postURL := plan.getPath() + "?bulk=true" + plan.placement() + position
	res, err := helpers.RetryOnParallelLock(ctx, func() (gjson.Result, error) {
		return r.client.Post(postURL, body.String(), plan.reqMods()...)
	})
	if err != nil {
		wrapped := fmt.Errorf("failed to create %d access rule(s) (first key %q): %s, %s", len(keys), keys[0], err, res.String())
		if strings.Contains(err.Error(), "StatusCode 409") ||
			(strings.Contains(err.Error(), "StatusCode 400") && strings.Contains(res.String(), "already exists")) {
			return mzeConflictError{wrapped}
		}
		return wrapped
	}

	byName := map[string]gjson.Result{}
	for _, rule := range res.Get("items").Array() {
		byName[rule.Get("name").String()] = rule
	}
	var missing []string
	for _, key := range keys {
		item := plan.Items[key]
		rule, found := byName[item.Name.ValueString()]
		if !found || rule.Get("id").String() == "" {
			missing = append(missing, key)
			continue
		}
		item.applyResponse(rule)
		work[key] = item
		created[key] = true
	}
	if len(missing) > 0 {
		return fmt.Errorf("the FMC accepted the bulk create but returned no id for key(s) %s", strings.Join(missing, ", "))
	}
	return nil
}

// adoptExisting takes over rules that already exist under the planned name in
// this resource's category/section (for example after an interrupted apply):
// the rule keeps its id and is overwritten in place. It returns the keys that
// do not exist yet.
func (r *MzeAccessRulesResource) adoptExisting(ctx context.Context, plan MzeAccessRules, keys []string, work map[string]MzeAccessRulesItem, created map[string]bool, diags *diag.Diagnostics) ([]string, error) {
	existing, err := r.listAllByName(ctx, plan)
	if err != nil {
		return nil, err
	}
	owned := make(map[string]string, len(work))
	for key, item := range work {
		owned[item.Id.ValueString()] = key
	}

	var remaining []string
	for _, key := range keys {
		item := plan.Items[key]
		name := item.Name.ValueString()
		rule, found := existing[name]
		if !found {
			remaining = append(remaining, key)
			continue
		}
		id := rule.Get("id").String()
		if problem := plan.wrongPlace(rule); problem != "" {
			return nil, fmt.Errorf("key %q: an access rule named %q already exists (id %s) but %s; rule names are unique in a policy, so it cannot be created or adopted", key, name, id, problem)
		}
		if other, taken := owned[id]; taken {
			return nil, fmt.Errorf("key %q: the name %q is still used by key %q of this resource (id %s); rename in two applies", key, name, other, id)
		}
		item.Id = types.StringValue(id)
		res, err := helpers.RetryOnParallelLock(ctx, func() (gjson.Result, error) {
			return r.client.Put(plan.getPath()+"/"+url.PathEscape(id), item.ruleBody(ctx, true), plan.reqMods()...)
		})
		if err != nil {
			return nil, fmt.Errorf("key %q: failed to overwrite adopted access rule %q (id %s): %s, %s", key, name, id, err, res.String())
		}
		item.applyResponse(res)
		work[key] = item
		created[key] = true
		owned[id] = key
		msg := fmt.Sprintf("Access rule %q (id %s) already existed on the FMC. It was adopted under key %q and overwritten with the configured values; its id is unchanged.", name, id, key)
		tflog.Warn(ctx, msg)
		diags.AddWarning("Existing access rule adopted", msg)
	}
	return remaining, nil
}

// listAllByName lists every rule of the policy by exact name. Only used on the
// conflict path; the name filter is not used here because its index lags
// behind writes for a moment.
func (r *MzeAccessRulesResource) listAllByName(_ context.Context, data MzeAccessRules) (map[string]gjson.Result, error) {
	out := map[string]gjson.Result{}
	for offset := 0; ; offset += 1000 {
		res, err := r.client.Get(fmt.Sprintf("%s?expanded=true&limit=1000&offset=%d", data.getPath(), offset), data.reqMods()...)
		if err != nil {
			return nil, fmt.Errorf("failed to list access rules: %s, %s", err, res.String())
		}
		items := res.Get("items").Array()
		for _, rule := range items {
			out[rule.Get("name").String()] = rule
		}
		if len(items) < 1000 {
			return out, nil
		}
	}
}

// deleteRules bulk-deletes the given keys (ids taken from `from`) and removes
// them from work as each batch succeeds. A rule that is already gone counts as
// deleted.
func (r *MzeAccessRulesResource) deleteRules(ctx context.Context, from MzeAccessRules, keys []string, work map[string]MzeAccessRulesItem) error {
	if len(keys) == 0 {
		return nil
	}
	// Apparently, the bulk DELETE has a race. Stabilize (as fmc_access_rules does):
	defer time.Sleep(2 * time.Second)

	var batches [][]string
	var batch []string
	length := 0
	for _, key := range keys {
		id := from.Items[key].Id.ValueString()
		if id == "" {
			delete(work, key)
			continue
		}
		batch = append(batch, key)
		length += len(id) + 1
		if length >= maxUrlParamLength {
			batches = append(batches, batch)
			batch, length = nil, 0
		}
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}

	for _, batch := range batches {
		ids := make([]string, len(batch))
		for i, key := range batch {
			ids[i] = from.Items[key].Id.ValueString()
		}
		urlPath := from.getPath() + "?bulk=true&filter=ids:" + url.QueryEscape(strings.Join(ids, ","))
		res, err := helpers.RetryOnParallelLock(ctx, func() (gjson.Result, error) {
			return r.client.Delete(urlPath, from.reqMods()...)
		})
		if err == nil {
			for _, key := range batch {
				delete(work, key)
			}
			continue
		}
		if !strings.Contains(err.Error(), "StatusCode 404") {
			return fmt.Errorf("failed to bulk-delete %d access rule(s): %s, %s", len(batch), err, res.String())
		}
		// One id that no longer exists fails the whole batch with 404 and
		// deletes nothing: fall back to one by one, where 404 means gone.
		tflog.Debug(ctx, "bulk delete returned 404; deleting the batch one by one")
		for i, key := range batch {
			res, err := helpers.RetryOnParallelLock(ctx, func() (gjson.Result, error) {
				return r.client.Delete(from.getPath()+"/"+url.PathEscape(ids[i]), from.reqMods()...)
			})
			if err != nil && !strings.Contains(err.Error(), "StatusCode 404") {
				return fmt.Errorf("key %q: failed to delete access rule (id %s): %s, %s", key, ids[i], err, res.String())
			}
			delete(work, key)
		}
	}
	return nil
}

// ─── Delete ──────────────────────────────────────────────────────────────────

func (r *MzeAccessRulesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state MzeAccessRules
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Debug(ctx, fmt.Sprintf("%s: Beginning Delete", state.Id.ValueString()))
	work := make(map[string]MzeAccessRulesItem, len(state.Items))
	for key, item := range state.Items {
		work[key] = item
	}
	if err := r.deleteRules(ctx, state, state.sortedKeys(), work); err != nil {
		// Keep the rules that were not deleted in state.
		state.Items = work
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Failed to delete access rules: %s", err))
		return
	}
	tflog.Debug(ctx, fmt.Sprintf("%s: Delete finished successfully", state.Id.ValueString()))
	resp.State.RemoveResource(ctx)
}

// ─── Import ──────────────────────────────────────────────────────────────────

// mzeAccessRulesImport is the import id: a JSON object (rule keys may contain
// ':' '>' ',' '[' ']', so a delimiter-based id is not safe).
type mzeAccessRulesImport struct {
	Domain                string                     `json:"domain"`
	AccessControlPolicyId string                     `json:"access_control_policy_id"`
	CategoryName          string                     `json:"category_name"`
	Section               string                     `json:"section"`
	Items                 map[string]json.RawMessage `json:"items"`
}

// mzeAccessRulesImportItem is the object form of one imported item. It carries
// the attributes that cannot be read back from the FMC.
type mzeAccessRulesImportItem struct {
	Id          string  `json:"id"`
	Description *string `json:"description"`
	OrderGroup  *string `json:"order_group"`
	OrderRank   *int64  `json:"order_rank"`
}

const mzeAccessRulesImportHelp = `Expected a JSON object:
  {"domain":"Global","access_control_policy_id":"<acp id>","category_name":"<category>","items":{"<key>":"<rule id>"}}
"domain" is optional, "section" replaces "category_name" for rules outside a category, and "items" may be empty.
An item may also be an object carrying the attributes the FMC cannot return:
  {"<key>":{"id":"<rule id>","description":"...","order_group":"...","order_rank":1}}`

func (r *MzeAccessRulesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	fail := func(problem string) {
		resp.Diagnostics.AddError("Import error", problem+"\n\n"+mzeAccessRulesImportHelp)
	}
	var in mzeAccessRulesImport
	dec := json.NewDecoder(strings.NewReader(req.ID))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		fail(fmt.Sprintf("The import id is not valid JSON for this resource: %s.", err))
		return
	}
	if in.AccessControlPolicyId == "" {
		fail(`"access_control_policy_id" is required.`)
		return
	}
	if in.CategoryName != "" && in.Section != "" {
		fail(`"category_name" and "section" are mutually exclusive.`)
		return
	}

	state := MzeAccessRules{
		Id:                    types.StringValue(uuid.NewString()),
		Domain:                types.StringNull(),
		AccessControlPolicyId: types.StringValue(in.AccessControlPolicyId),
		CategoryName:          types.StringNull(),
		Section:               types.StringNull(),
		Items:                 make(map[string]MzeAccessRulesItem, len(in.Items)),
	}
	if in.Domain != "" {
		state.Domain = types.StringValue(in.Domain)
	}
	if in.CategoryName != "" {
		state.CategoryName = types.StringValue(in.CategoryName)
	}
	if in.Section != "" {
		state.Section = types.StringValue(in.Section)
	}

	seen := make(map[string]string, len(in.Items))
	for key, raw := range in.Items {
		var parsed mzeAccessRulesImportItem
		if err := json.Unmarshal(raw, &parsed.Id); err != nil {
			itemDec := json.NewDecoder(strings.NewReader(string(raw)))
			itemDec.DisallowUnknownFields()
			if err := itemDec.Decode(&parsed); err != nil {
				fail(fmt.Sprintf("Item %q must be a rule id string or an object with \"id\": %s.", key, err))
				return
			}
		}
		if parsed.Id == "" {
			fail(fmt.Sprintf("Item %q has no rule id.", key))
			return
		}
		if other, dup := seen[parsed.Id]; dup {
			fail(fmt.Sprintf("Items %q and %q both refer to rule id %s.", other, key, parsed.Id))
			return
		}
		seen[parsed.Id] = key
		if (parsed.OrderGroup == nil) != (parsed.OrderRank == nil) {
			fail(fmt.Sprintf("Item %q: \"order_group\" and \"order_rank\" must be given together.", key))
			return
		}
		item := MzeAccessRulesItem{}
		item.Id = types.StringValue(parsed.Id)
		if parsed.Description != nil {
			item.Description = types.StringValue(*parsed.Description)
		}
		if parsed.OrderGroup != nil {
			item.OrderGroup = types.StringValue(*parsed.OrderGroup)
			item.OrderRank = types.Int64Value(*parsed.OrderRank)
		}
		state.Items[key] = item
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	helpers.SetFlagImporting(ctx, true, resp.Private, &resp.Diagnostics)
}

// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// All rights reserved.
//
// Licensed under the Mozilla Public License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://mozilla.org/MPL/2.0/
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// SPDX-License-Identifier: MPL-2.0

package provider

// Fork patch — not generated. See PATCHES.md § Patch 13.
//
// Drift handling for fmc_mze_network_groups that the shared, generated
// NetworkGroups model does not provide:
//
//   - a group renamed on the FMC (same id, different name) is detected on Read
//     and renamed back in place on the next apply;
//   - literals, objects and child groups added to a managed group on the FMC
//     are read into state, so the next plan removes them in place.
//
// Everything works from the single bulk list call Read already makes; there
// are no per-item requests.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"

	"github.com/CiscoDevNet/terraform-provider-fmc/internal/provider/helpers"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/tidwall/gjson"
)

// mzeRenamedPrivateKey is the private-state key under which Read records the
// groups whose FMC name no longer matches their map key.
const mzeRenamedPrivateKey = "mze_renamed"

// mzeRenamedGroup describes one group that was renamed outside Terraform.
type mzeRenamedGroup struct {
	Id      string `json:"id"`
	FmcName string `json:"fmc_name"`
}

var _ resource.ResourceWithModifyPlan = &MzeNetworkGroupsResource{}

// networkGroupLiteralKey returns the key under which two literal values count
// as the same network group member: the canonical IP form (helpers.NormalizeIP)
// with a full-length host prefix dropped, because FMC stores 10.0.0.1/32 as
// 10.0.0.1 and 2001:db8::1/128 as 2001:db8::1.
func networkGroupLiteralKey(value string) string {
	if p, err := netip.ParsePrefix(value); err == nil && p.Bits() == p.Addr().BitLen() {
		return p.Addr().String()
	}
	return helpers.NormalizeIP(value)
}

// networkGroupsIndexById indexes the items of an FMC list response by id.
func networkGroupsIndexById(res gjson.Result) map[string]gjson.Result {
	byId := make(map[string]gjson.Result)
	for _, v := range res.Get("items").Array() {
		if id := v.Get("id").String(); id != "" {
			byId[id] = v
		}
	}
	return byId
}

// networkGroupsFindRenamed returns, keyed by configured name (the map key),
// every state item whose id still exists on the FMC under a different name.
func networkGroupsFindRenamed(state NetworkGroups, byId map[string]gjson.Result) map[string]mzeRenamedGroup {
	renamed := map[string]mzeRenamedGroup{}
	for name, item := range state.Items {
		id := item.Id.ValueString()
		if id == "" {
			continue
		}
		fmcItem, found := byId[id]
		if !found {
			continue
		}
		if fmcName := fmcItem.Get("name").String(); fmcName != "" && fmcName != name {
			renamed[name] = mzeRenamedGroup{Id: id, FmcName: fmcName}
		}
	}
	return renamed
}

// networkGroupsMergeUnmanaged appends to each state item the literals, objects
// and child groups that exist on the FMC but are not in state. fromBodyPartial
// deliberately refreshes only the elements already in state, which hides
// members added outside Terraform; adding them here makes the next plan remove
// them. Matching uses the same keys as fromBodyPartial (normalised literal
// value, object id), so values that differ only in notation produce no diff,
// and an item with no members on either side keeps its null/empty value.
//
// res must already be processed by synthesizeNetworkGroups, so that child
// groups owned by this resource are listed in "network_groups", not "objects".
func networkGroupsMergeUnmanaged(ctx context.Context, state *NetworkGroups, byId map[string]gjson.Result) {
	for name, item := range state.Items {
		id := item.Id.ValueString()
		if id == "" {
			continue
		}
		fmcItem, found := byId[id]
		if !found {
			continue
		}

		seenLiterals := make(map[string]bool, len(item.Literals))
		for _, l := range item.Literals {
			seenLiterals[networkGroupLiteralKey(l.Value.ValueString())] = true
		}
		for _, l := range fmcItem.Get("literals").Array() {
			value := l.Get("value").String()
			key := networkGroupLiteralKey(value)
			if value == "" || seenLiterals[key] {
				continue
			}
			seenLiterals[key] = true
			tflog.Debug(ctx, fmt.Sprintf("network group %q (id=%s): literal %q exists on FMC but not in state", name, id, value))
			item.Literals = append(item.Literals, NetworkGroupsItemsLiterals{Value: types.StringValue(value)})
		}

		seenObjects := make(map[string]bool, len(item.Objects))
		for _, o := range item.Objects {
			seenObjects[o.Id.ValueString()] = true
		}
		for _, o := range fmcItem.Get("objects").Array() {
			objectId := o.Get("id").String()
			if objectId == "" || seenObjects[objectId] {
				continue
			}
			seenObjects[objectId] = true
			tflog.Debug(ctx, fmt.Sprintf("network group %q (id=%s): object %s exists on FMC but not in state", name, id, objectId))
			item.Objects = append(item.Objects, NetworkGroupsItemsObjects{
				Id:   types.StringValue(objectId),
				Name: types.StringValue(o.Get("name").String()),
			})
		}

		// A non-null network_groups set is already refreshed in full by
		// fromBodyPartial; only the null case can hide an added child group.
		if children := fmcItem.Get("network_groups").Array(); item.NetworkGroups.IsNull() && len(children) > 0 {
			tflog.Debug(ctx, fmt.Sprintf("network group %q (id=%s): child groups exist on FMC but not in state", name, id))
			item.NetworkGroups = helpers.GetStringSet(children)
		}

		state.Items[name] = item
	}
}

// ModifyPlan forces an in-place update of every group that Read found renamed
// on the FMC. The group name is the map key, so a rename leaves no attribute
// that differs between state and configuration; marking the computed "type"
// as unknown is what makes Terraform plan an update for that item. Update then
// PUTs the configured name back onto the same id.
func (r *MzeNetworkGroupsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// Nothing to do on create (no state) or destroy (no plan).
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}

	raw, diags := req.Private.GetKey(ctx, mzeRenamedPrivateKey)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() || len(raw) == 0 {
		return
	}
	renamed := map[string]mzeRenamedGroup{}
	if err := json.Unmarshal(raw, &renamed); err != nil {
		resp.Diagnostics.AddWarning("Rename detection skipped",
			fmt.Sprintf("Could not decode the recorded list of renamed network groups: %s. Run a refresh to rebuild it.", err))
		return
	}
	if len(renamed) == 0 {
		return
	}

	var planItems types.Map
	diags = req.Plan.GetAttribute(ctx, path.Root("items"), &planItems)
	if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
		return
	}
	if planItems.IsNull() || planItems.IsUnknown() {
		return
	}
	planned := planItems.Elements()

	names := make([]string, 0, len(renamed))
	for name := range renamed {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		// A renamed group that is no longer configured is simply deleted by id.
		if _, stillConfigured := planned[name]; !stillConfigured {
			continue
		}
		info := renamed[name]
		itemPath := path.Root("items").AtMapKey(name)

		// Only act while state still holds the id the rename was recorded for.
		var stateId types.String
		if d := req.State.GetAttribute(ctx, itemPath.AtName("id"), &stateId); d.HasError() || stateId.ValueString() != info.Id {
			continue
		}

		diags = resp.Plan.SetAttribute(ctx, itemPath.AtName("type"), types.StringUnknown())
		if resp.Diagnostics.Append(diags...); resp.Diagnostics.HasError() {
			return
		}
		resp.Diagnostics.AddWarning("Network group renamed outside Terraform",
			fmt.Sprintf("Network group %q (id=%s) is named %q on the FMC. It will be renamed back in place; its id does not change.",
				name, info.Id, info.FmcName))
	}
}

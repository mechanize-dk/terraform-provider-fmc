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

// Fork patch — not generated. See PATCHES.md § Patch 2.
//
// networkGroupsFindOrCreate is the "find first" idempotency fallback for
// fmc_network_groups bulk creates. When the bulk POST returns a conflict it is
// called instead of the paginate-all approach. For each group it uses the
// nameOrValue filter to look it up; if found it imports the ID, if not it POSTs
// to create it.
//
// An adopted group whose content differs from the configuration is updated in
// place (PUT on the existing id) and reported with a warning, so the apply
// converges instead of leaving FMC with content that state does not describe.
// A group that already matches (the usual case after a bulk POST that FMC
// processed but did not answer) is adopted without a request or a warning.

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	fmc "github.com/netascode/go-fmc"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func networkGroupsFindOrCreate(
	ctx context.Context,
	plan NetworkGroups,
	ret *NetworkGroups,
	bulk *networkGroupsBulk,
	bodyParts []string,
	client *fmc.Client,
	reqMods ...func(*fmc.Req),
) diag.Diagnostics {
	if ret.Items == nil && len(bulk.groups) != 0 {
		ret.Items = map[string]NetworkGroupsItems{}
	}
	var warnings diag.Diagnostics
	for i, g := range bulk.groups {
		name := g.name

		// Check if the group already exists using a targeted filter query.
		filterQuery := "?limit=1000&expanded=true&filter=" + url.QueryEscape("nameOrValue:"+name)
		listRes, listErr := client.Get(plan.getPath()+filterQuery, reqMods...)
		if listErr != nil {
			return append(warnings,
				diag.NewErrorDiagnostic("Client Error", fmt.Sprintf(
					"Network group '%s': failed to query existing objects: %s, %s", name, listErr, listRes.String())),
			)
		}
		var existingID, existingType string
		var existing gjson.Result
		for _, v := range listRes.Get("items").Array() {
			if v.Get("name").String() == name {
				existingID = v.Get("id").String()
				existingType = v.Get("type").String()
				existing = v
				break
			}
		}

		if existingID != "" {
			// Group already exists — import its ID, and make its content match
			// the configuration if it does not already.
			if !networkGroupContentEqual(bodyParts[i], existing) {
				putBody, _ := sjson.Set(bodyParts[i], "id", existingID)
				putRes, putErr := client.Put(plan.getPath()+"/"+url.QueryEscape(existingID), putBody, reqMods...)
				if putErr != nil {
					return append(warnings,
						diag.NewErrorDiagnostic("Client Error", fmt.Sprintf(
							"Network group '%s' already exists on FMC (id=%s) with different content, and updating it to the configured content failed: %s, %s",
							name, existingID, putErr, putRes.String())),
					)
				}
				msg := fmt.Sprintf("Network group '%s' already existed on FMC (id=%s) with different content. "+
					"It was adopted and its content was overwritten with the configured values; its id is unchanged.", name, existingID)
				tflog.Warn(ctx, msg)
				warnings.AddWarning("Existing network group adopted and overwritten", msg)
			}
			tmp := plan.Items[name]
			tmp.Id = types.StringValue(existingID)
			tmp.Type = types.StringValue(existingType)
			ret.Items[name] = tmp
			tflog.Debug(ctx, fmt.Sprintf("%s: Network group '%s' already exists (id=%s), imported",
				plan.Id.ValueString(), name, existingID))
		} else {
			// Group does not exist — create it.
			itemRes, itemErr := client.Post(plan.getPath(), bodyParts[i], reqMods...)
			if itemErr != nil {
				return append(warnings,
					diag.NewErrorDiagnostic("Client Error", fmt.Sprintf(
						"Failed to create network group '%s': %s, %s", name, itemErr, itemRes.String())),
				)
			}
			tmp := plan.Items[name]
			tmp.Id = types.StringValue(itemRes.Get("id").String())
			tmp.Type = types.StringValue(itemRes.Get("type").String())
			ret.Items[name] = tmp
		}
	}
	return warnings
}

// networkGroupContentEqual reports whether an existing FMC network group
// already carries the content of the body that would have created it:
// description, overridable, and the sets of literals and member objects.
// Literals are compared in normalised form and both sets ignore order and
// duplicates, mirroring how Read matches them.
func networkGroupContentEqual(desiredBody string, existing gjson.Result) bool {
	desired := gjson.Parse(desiredBody)

	if strings.TrimSpace(desired.Get("description").String()) != strings.TrimSpace(existing.Get("description").String()) {
		return false
	}
	if desired.Get("overridable").Bool() != existing.Get("overridable").Bool() {
		return false
	}

	keySet := func(items gjson.Result, key func(gjson.Result) string) map[string]bool {
		set := map[string]bool{}
		for _, v := range items.Array() {
			if k := key(v); k != "" {
				set[k] = true
			}
		}
		return set
	}
	sameSet := func(a, b map[string]bool) bool {
		if len(a) != len(b) {
			return false
		}
		for k := range a {
			if !b[k] {
				return false
			}
		}
		return true
	}
	literalKey := func(v gjson.Result) string { return networkGroupLiteralKey(v.Get("value").String()) }
	objectKey := func(v gjson.Result) string { return v.Get("id").String() }

	return sameSet(keySet(desired.Get("literals"), literalKey), keySet(existing.Get("literals"), literalKey)) &&
		sameSet(keySet(desired.Get("objects"), objectKey), keySet(existing.Get("objects"), objectKey))
}

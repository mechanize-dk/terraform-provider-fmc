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

// Fork patch — not generated. Unit tests for PATCHES.md § Patch 13.

import (
	"context"
	"sort"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/tidwall/gjson"
)

func literalValues(item NetworkGroupsItems) []string {
	out := make([]string, 0, len(item.Literals))
	for _, l := range item.Literals {
		out = append(out, l.Value.ValueString())
	}
	sort.Strings(out)
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestNetworkGroupsFindRenamed(t *testing.T) {
	byId := networkGroupsIndexById(gjson.Parse(`{"items":[
		{"id":"id-1","name":"keep"},
		{"id":"id-2","name":"renamed-on-fmc"}
	]}`))
	state := NetworkGroups{Items: map[string]NetworkGroupsItems{
		"keep":    {Id: types.StringValue("id-1")},
		"wanted":  {Id: types.StringValue("id-2")},
		"gone":    {Id: types.StringValue("id-3")},
		"pending": {Id: types.StringNull()},
	}}

	got := networkGroupsFindRenamed(state, byId)

	if len(got) != 1 {
		t.Fatalf("expected exactly one renamed group, got %d: %+v", len(got), got)
	}
	if got["wanted"] != (mzeRenamedGroup{Id: "id-2", FmcName: "renamed-on-fmc"}) {
		t.Errorf("unexpected rename record: %+v", got["wanted"])
	}
}

func TestNetworkGroupsMergeUnmanaged(t *testing.T) {
	lit := func(values ...string) []NetworkGroupsItemsLiterals {
		out := make([]NetworkGroupsItemsLiterals, 0, len(values))
		for _, v := range values {
			out = append(out, NetworkGroupsItemsLiterals{Value: types.StringValue(v)})
		}
		return out
	}

	tests := []struct {
		name         string
		stateLits    []NetworkGroupsItemsLiterals
		fmcJSON      string
		wantLiterals []string
		wantNilLits  bool
		wantObjects  int
	}{
		{
			name:         "extra literal on FMC is added",
			stateLits:    lit("10.0.0.0/24"),
			fmcJSON:      `{"literals":[{"value":"10.0.0.0/24"},{"value":"10.9.9.9"}]}`,
			wantLiterals: []string{"10.0.0.0/24", "10.9.9.9"},
		},
		{
			name:         "host /32 and bare host are the same literal",
			stateLits:    lit("10.0.0.1/32"),
			fmcJSON:      `{"literals":[{"value":"10.0.0.1"}]}`,
			wantLiterals: []string{"10.0.0.1/32"},
		},
		{
			name:         "IPv6 notation differences are the same literal",
			stateLits:    lit("2001:DB8:0:0:0:0:0:1", "10.0.0.0/8"),
			fmcJSON:      `{"literals":[{"value":"2001:db8::1"},{"value":"10.0.0.0/8"}]}`,
			wantLiterals: []string{"10.0.0.0/8", "2001:DB8:0:0:0:0:0:1"},
		},
		{
			name:         "duplicates on FMC are collapsed",
			stateLits:    lit("10.0.0.0/24"),
			fmcJSON:      `{"literals":[{"value":"10.0.0.0/24"},{"value":"10.1.1.1"},{"value":"10.1.1.1"}]}`,
			wantLiterals: []string{"10.0.0.0/24", "10.1.1.1"},
		},
		{
			name:        "no literals on either side stays null",
			stateLits:   nil,
			fmcJSON:     `{"objects":[{"id":"obj-1","name":"fqdn","type":"FQDN"}]}`,
			wantNilLits: true,
			wantObjects: 1,
		},
		{
			name:         "extra object on FMC is added",
			stateLits:    lit("10.0.0.0/24"),
			fmcJSON:      `{"literals":[{"value":"10.0.0.0/24"}],"objects":[{"id":"obj-1"},{"id":"obj-2","name":"added"}]}`,
			wantLiterals: []string{"10.0.0.0/24"},
			wantObjects:  2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fmcItem := gjson.Parse(tc.fmcJSON)
			item := NetworkGroupsItems{
				Id:            types.StringValue("id-1"),
				NetworkGroups: types.SetNull(types.StringType),
				Literals:      tc.stateLits,
			}
			if tc.wantObjects > 0 {
				item.Objects = []NetworkGroupsItemsObjects{{Id: types.StringValue("obj-1")}}
			}
			state := NetworkGroups{Items: map[string]NetworkGroupsItems{"g": item}}

			networkGroupsMergeUnmanaged(context.Background(), &state, map[string]gjson.Result{"id-1": fmcItem})

			got := state.Items["g"]
			if tc.wantNilLits {
				if got.Literals != nil {
					t.Errorf("literals should stay nil, got %v", literalValues(got))
				}
			} else if !sameStrings(literalValues(got), tc.wantLiterals) {
				t.Errorf("literals = %v, want %v", literalValues(got), tc.wantLiterals)
			}
			if len(got.Objects) != tc.wantObjects {
				t.Errorf("objects count = %d, want %d", len(got.Objects), tc.wantObjects)
			}
		})
	}
}

func TestNetworkGroupsMergeUnmanagedSkipsUnknownItems(t *testing.T) {
	state := NetworkGroups{Items: map[string]NetworkGroupsItems{
		"deleted-on-fmc": {Id: types.StringValue("id-missing")},
		"not-created":    {Id: types.StringNull()},
	}}

	networkGroupsMergeUnmanaged(context.Background(), &state, map[string]gjson.Result{})

	for name, item := range state.Items {
		if item.Literals != nil || item.Objects != nil {
			t.Errorf("item %q must be left untouched, got %+v", name, item)
		}
	}
}

func TestNetworkGroupContentEqual(t *testing.T) {
	tests := []struct {
		name     string
		desired  string
		existing string
		want     bool
	}{
		{
			name:     "identical content in different notation and order",
			desired:  `{"name":"g","literals":[{"value":"10.0.0.1/32"},{"value":"10.1.0.0/16"}],"objects":[{"id":"a"},{"id":"b"}]}`,
			existing: `{"name":"g","overridable":false,"literals":[{"value":"10.1.0.0/16","type":"Network"},{"value":"10.0.0.1","type":"Host"}],"objects":[{"id":"b"},{"id":"a"}]}`,
			want:     true,
		},
		{
			name:     "different literal",
			desired:  `{"literals":[{"value":"10.253.71.0/24"}]}`,
			existing: `{"literals":[{"value":"10.253.70.0/24"}]}`,
			want:     false,
		},
		{
			name:     "extra literal on FMC",
			desired:  `{"literals":[{"value":"10.0.0.0/24"}]}`,
			existing: `{"literals":[{"value":"10.0.0.0/24"},{"value":"10.9.9.9"}]}`,
			want:     false,
		},
		{
			name:     "missing description on FMC",
			desired:  `{"description":"Terraform controlled","literals":[{"value":"10.0.0.0/24"}]}`,
			existing: `{"literals":[{"value":"10.0.0.0/24"}]}`,
			want:     false,
		},
		{
			name:     "blank description on FMC equals no description",
			desired:  `{"literals":[{"value":"10.0.0.0/24"}]}`,
			existing: `{"description":" ","literals":[{"value":"10.0.0.0/24"}]}`,
			want:     true,
		},
		{
			name:     "different overridable",
			desired:  `{"overridable":true,"literals":[{"value":"10.0.0.0/24"}]}`,
			existing: `{"overridable":false,"literals":[{"value":"10.0.0.0/24"}]}`,
			want:     false,
		},
		{
			name:     "different member object",
			desired:  `{"objects":[{"id":"a"}]}`,
			existing: `{"objects":[{"id":"z"}]}`,
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := networkGroupContentEqual(tc.desired, gjson.Parse(tc.existing)); got != tc.want {
				t.Errorf("networkGroupContentEqual = %v, want %v", got, tc.want)
			}
		})
	}
}

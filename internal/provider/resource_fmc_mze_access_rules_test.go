// Copyright © 2023 Cisco Systems, Inc. and its affiliates.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestMzeFilterToken(t *testing.T) {
	cases := map[string]string{
		"app.web->db.tcp_443 (3f9a0c1d2e4b5a6c)": "app.web-",
		"plain-name_1.x (abc)":                   "plain-name_1.x (abc)",
		"a>b":                                    "",
		"ab,cd":                                  "",
		"abc ,de":                                "abc",
		"":                                       "",
		"ota:core":                               "ota",
		"æøå-rule":                               "",
	}
	for name, want := range cases {
		if got := mzeFilterToken(name); got != want {
			t.Errorf("mzeFilterToken(%q) = %q, want %q", name, got, want)
		}
	}
}

// The schema is derived from fmc_access_rules at run time; make sure that
// still works and that the fork-specific attributes are in place.
func TestMzeAccessRulesSchema(t *testing.T) {
	var resp resource.SchemaResponse
	(&MzeAccessRulesResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", resp.Diagnostics)
	}
	if diags := resp.Schema.ValidateImplementation(context.Background()); diags.HasError() {
		t.Fatalf("schema implementation: %v", diags)
	}
	for _, name := range []string{"id", "domain", "access_control_policy_id", "category_name", "section", "items"} {
		if _, ok := resp.Schema.Attributes[name]; !ok {
			t.Errorf("missing top-level attribute %q", name)
		}
	}
}

// Two items that differ only in the order of set elements, or in attributes
// that are not sent to the FMC, must compare equal (no needless PUT).
func TestMzeContentKey(t *testing.T) {
	ctx := context.Background()
	mk := func(zones ...string) MzeAccessRulesItem {
		it := MzeAccessRulesItem{}
		it.Name = types.StringValue("r")
		it.Action = types.StringValue("ALLOW")
		for _, z := range zones {
			it.SourceZones = append(it.SourceZones, AccessRulesItemsSourceZones{Id: types.StringValue(z)})
		}
		return it
	}
	a, b := mk("z1", "z2"), mk("z2", "z1")
	b.Id = types.StringValue("some-id")
	b.OrderGroup = types.StringValue("g")
	b.OrderRank = types.Int64Value(1)
	if a.contentKey(ctx) != b.contentKey(ctx) {
		t.Errorf("content keys differ:\n%s\n%s", a.contentKey(ctx), b.contentKey(ctx))
	}
	c := mk("z1", "z3")
	if a.contentKey(ctx) == c.contentKey(ctx) {
		t.Error("different zones must give different content keys")
	}
}

---
page_title: "fmc_mze_access_rules Resource - fmc"
subcategory: "Policies"
description: |-
  Manages a set of Access Rules in one category (or section) of an Access Control Policy in bulk, keyed by a caller-chosen key. Intended for one tenant's rules in a policy shared with other tenants.
  A change only touches the rules that changed: new keys are created, changed keys are updated in place (the rule id is kept, also on rename) and removed keys are deleted last. The order of rules is not managed, except inside an order_group.
  Only rules whose ids are in this resource's state are ever read, changed, moved or deleted.
  Requires FMC 10.1.1 or newer.
---

# fmc_mze_access_rules (Resource)

Manages a set of Access Rules in one category (or section) of an Access Control Policy in bulk, keyed by a caller-chosen key. Intended for one tenant's rules in a policy shared with other tenants.
 A change only touches the rules that changed: new keys are created, changed keys are updated in place (the rule id is kept, also on rename) and removed keys are deleted last. The order of rules is not managed, except inside an `order_group`.
 Only rules whose ids are in this resource's state are ever read, changed, moved or deleted.
 Requires FMC 10.1.1 or newer.

## Example Usage

```terraform
resource "fmc_mze_access_rules" "example" {
  access_control_policy_id = "76d24097-41c4-4558-a4d0-a8c07ac08470"
  category_name            = "tenant:mobile-core"

  items = {
    # The map key is a stable identifier of your choice; it is never sent to the FMC.
    "rule:app:web->db:tcp_443" = {
      name               = "app.web->db.tcp_443"
      action             = "ALLOW"
      enabled            = true
      send_events_to_fmc = true
      send_syslog        = true
      log_connection_end = true
      source_zones       = [{ id = "76d24097-41c4-4558-a4d0-a8c07ac08470" }]
      destination_zones  = [{ id = "76d24097-41c4-4558-a4d0-a8c07ac08471" }]
      source_network_objects = [
        { id = "76d24097-41c4-4558-a4d0-a8c07ac08472", type = "NetworkGroup" }
      ]
      destination_network_objects = [
        { id = "76d24097-41c4-4558-a4d0-a8c07ac08473", type = "Host" }
      ]
      destination_port_literals = [
        { type = "PortLiteral", protocol = "6", port = "443" }
      ]
    }

    # Two rules whose relative order matters: rank 1 is kept above rank 2.
    "rule:app:web->db:deny-admin" = {
      name                        = "app.web->db.deny-admin"
      action                      = "BLOCK"
      order_group                 = "web-db"
      order_rank                  = 1
      destination_network_objects = [{ id = "76d24097-41c4-4558-a4d0-a8c07ac08473", type = "Host" }]
      destination_port_literals   = [{ type = "PortLiteral", protocol = "6", port = "8443" }]
    }
    "rule:app:web->db:any" = {
      name                        = "app.web->db.any"
      action                      = "ALLOW"
      order_group                 = "web-db"
      order_rank                  = 2
      destination_network_objects = [{ id = "76d24097-41c4-4558-a4d0-a8c07ac08473", type = "Host" }]
    }
  }
}
```

## Behaviour

`items` is a map. The provider compares state and plan **by key** and applies the difference in this order:

1. **Create** the new keys with a bulk `POST` (chunks of 1000).
2. **Move** ordered-group members that are out of order (see below).
3. **Update** the changed keys with one `PUT` each. The rule id is kept; a changed `name` is a rename in place.
4. **Delete** the removed keys with a bulk `DELETE`.

Deletes come last, so an apply that fails part-way leaves extra rules on the FMC, never missing ones. After a failed update the state holds what actually exists on the FMC.

- A rule that was **deleted on the FMC** is removed from state on the next read and re-created under its key.
- A rule that was **renamed or changed on the FMC** is put back in place, keeping its id.
- A rule that was **moved on the FMC** gets a new id from the FMC. The next read finds it again by its name in the same category and records the new id.
- If a rule with the configured name **already exists** in the same category (for example after an interrupted apply), it is adopted: its id is kept, it is overwritten with the configured values and a warning names it. A failed *create* of the whole resource saves no state for this reason; simply apply again.
- Only rules whose ids are in this resource's state are ever read, changed, moved or deleted. Rules of other owners in the same policy are not touched.
- A rule that was moved to another category on the FMC is not moved back.

### Ordered groups

The order of rules is **not managed**, with one exception: rules that share an `order_group` are kept in ascending `order_rank` relative to each other (a lower rank sits higher up and is matched first).

- Members do not have to be adjacent. Where the group sits in the category, and its position relative to any other rule or group, is never checked or changed.
- A group that is entirely new is appended in rank order. A new member of an existing group is inserted directly before the member with the next higher rank (or directly after the one with the next lower rank).
- A member is moved only when its group's order is broken: by a rank change, by joining a group, or by a change made on the FMC. Only the smallest possible set of members is moved. Leaving a group never moves a rule.
- **The FMC gives a moved rule a new id.** The plan shows the `id` of each member that will be moved as `(known after apply)` and prints a warning naming them. Anything that references `items[<key>].id` of such a rule changes with it.
- Rule indexes count across the whole policy and shift when anybody adds or removes a rule above. The provider reads the neighbour's index right before each positional call and, after the apply, re-reads every group it touched. A group found out of order is re-placed (up to 3 times); if that is not possible the apply fails and names the group and its rules. It never leaves a group silently out of order.
- You should still **serialize writes to one Access Control Policy**. The FMC also allows only one REST API session per user: a second process that logs in with the same user invalidates the first one's token.

`terraform validate` and `terraform plan` reject `order_rank` without `order_group` (and the reverse), two members of a group with the same rank, and a group with fewer than 2 members.

### Differences from `fmc_access_rules` items

The item attributes are those of `fmc_access_rules`, plus `order_group` and `order_rank`, with these differences:

- `id` keeps its value across every operation except a re-create of the rule and a move of an ordered-group member.
- `variable_set_id` is optional and computed. The FMC assigns its default variable set to every rule; when the attribute is not configured that value is kept in state and does not show up as a change.
- `description` is write-only on the FMC: it is sent, but the FMC never returns it. It can therefore not be read on import (see below), and a change made to it on the FMC is not detected.
- Like `fmc_access_rules`, a normal read only refreshes the values an item already manages. Fields the FMC adds on its own (for example extra fields or a different case of `type` on zones, `log_connection_begin`, `syslog_severity`) therefore never produce a diff. A `null` collection and one the FMC returns empty are treated alike; prefer `null` over `[]` in the configuration, since Terraform itself reports `[]` against an imported `null` as a change.

## Import

The import id is a JSON object, because item keys may contain `:`, `>`, `,`, `[` and `]`:

```json
{"domain":"Global","access_control_policy_id":"<acp id>","category_name":"<category>","items":{"<key>":"<rule id>"}}
```

- `domain` is optional. `section` (`mandatory` or `default`) replaces `category_name` for rules outside a category.
- **`domain`, `access_control_policy_id`, `category_name` and `section` must be exactly what the configuration sets.** All four force replacement, so a difference (for example `"domain":"Global"` in the import id while the configuration sets no `domain`) makes the plan replace the resource, which deletes and re-creates every rule. Check that the plan says `0 to add, 0 to destroy` before applying a migration.
- `items` maps every key to the id of an existing rule. It may be empty, which gives a resource with no rules. Several thousand entries are fine.
- A rule that is not in the given category or section is rejected.
- An item may also be an object, to supply the attributes that cannot be read from the FMC. Without `description` here, a configuration that sets `description` shows an in-place update on the first plan after the import:

```json
{"<key>":{"id":"<rule id>","description":"...","order_group":"...","order_rank":1}}
```

Migrating from `fmc_access_rule` instances, with no change on the FMC and every rule id kept:

```terraform
removed {
  from = fmc_access_rule.legacy
  lifecycle {
    destroy = false
  }
}

import {
  to = fmc_mze_access_rules.tenant
  id = jsonencode({
    access_control_policy_id = local.acp_id
    category_name            = "tenant:mobile-core"
    items = { for key, rule in local.rules : key => {
      id          = local.legacy_rule_ids[key]
      description = rule.description
    } }
  })
}
```

<!-- schema generated by tfplugindocs -->
## Schema

### Required

- `access_control_policy_id` (String) Id of the Access Control Policy.

### Optional

- `category_name` (String) Name of the category that owns this rule. Either 'section' or 'category_name' can be set.
- `domain` (String) Name of the FMC domain
- `items` (Attributes Map) Map of Access Rules. The map key is a stable identifier chosen by the caller; it is never sent to the FMC. (see [below for nested schema](#nestedatt--items))
- `section` (String) The section of the policy to which the rule belongs. Either 'section' or 'category_name' can be set.
  - Choices: `default`, `mandatory`

### Read-Only

- `id` (String) Id of the object

<a id="nestedatt--items"></a>
### Nested Schema for `items`

Required:

- `action` (String) Rule action.
  - Choices: `ALLOW`, `TRUST`, `BLOCK`, `MONITOR`, `BLOCK_RESET`, `BLOCK_INTERACTIVE`, `BLOCK_RESET_INTERACTIVE`
- `name` (String) Name of the Access Rule. This name needs to be uqique within the policy.

Optional:

- `application_filter_objects` (Attributes Set) Set of Application Filtering objects. (see [below for nested schema](#nestedatt--items--application_filter_objects))
- `application_filters` (Attributes List) List of Application Filtering conditions. (see [below for nested schema](#nestedatt--items--application_filters))
- `applications` (Attributes Set) Set of applications. (see [below for nested schema](#nestedatt--items--applications))
- `description` (String) Rule description.
- `destination_dynamic_objects` (Attributes Set) Set of objects that represent dynamic destinations of traffic. (see [below for nested schema](#nestedatt--items--destination_dynamic_objects))
- `destination_network_literals` (Attributes Set) Set of objects that represent destinations of traffic (literally specified). (see [below for nested schema](#nestedatt--items--destination_network_literals))
- `destination_network_objects` (Attributes Set) Set of objects that represent destinations of traffic (Host, Network, Range, FQDN, Network Group, Country, Continent or Geolocation). (see [below for nested schema](#nestedatt--items--destination_network_objects))
- `destination_port_literals` (Attributes Set) Set of objects that represent protocol/port (literally specified). (see [below for nested schema](#nestedatt--items--destination_port_literals))
- `destination_port_objects` (Attributes Set) Set of objects representing destination ports associated with the rule. (see [below for nested schema](#nestedatt--items--destination_port_objects))
- `destination_sgt_objects` (Attributes Set) Set of objects representing the destination ISE Security Group Tags (SGT). (see [below for nested schema](#nestedatt--items--destination_sgt_objects))
- `destination_zones` (Attributes Set) Set of objects representing destination Security Zones associated with the access rule. (see [below for nested schema](#nestedatt--items--destination_zones))
- `enabled` (Boolean) Enable rule.
  - Default value: `true`
- `endpoint_device_types` (Attributes Set) Set of objects representing the source Endpoint Device Types. (see [below for nested schema](#nestedatt--items--endpoint_device_types))
- `file_policy_id` (String) Id of the File Policy for the rule action. Cannot be set when action is BLOCK, BLOCK_RESET, TRUST, MONITOR.
- `intrusion_policy_id` (String) Id of the Intrusion Policy for the rule action. Cannot be set when action is BLOCK, BLOCK_RESET, TRUST, MONITOR.
- `log_connection_begin` (Boolean) Log events at the beginning of the connection. If 'MONITOR' action is selected for access rule, `log_connection_begin` must be false or absent.
  - Default value: `false`
- `log_connection_end` (Boolean) Log events at the end of the connection. If 'MONITOR' action is selected for access rule, `log_connection_end` must be true.
  - Default value: `false`
- `log_files` (Boolean) Log file events.
  - Default value: `false`
- `order_group` (String) Name of an ordered group. Rules that share an `order_group` are kept in ascending `order_rank` order relative to each other. They do not have to be adjacent, and nothing is guaranteed about their position relative to any other rule. Requires `order_rank`; a group needs at least 2 members.
- `order_rank` (Number) Rank of the rule inside its `order_group`. A lower rank sits higher up in the policy and is matched first. Must be unique inside the group.
- `send_events_to_fmc` (Boolean) Send events to the Firepower Management Center event viewer. If 'MONITOR' action is selected for access rule, `send_events_to_fmc` must be true.
  - Default value: `false`
- `send_syslog` (Boolean) Send alerts to syslog.
  - Default value: `false`
- `snmp_alert_id` (String) Id of the SNMP alert associated with the access rule. Can be set only when either `log_connection_begin` or `log_connection_end` is true.
- `source_dynamic_objects` (Attributes Set) Set of objects that represent dynamic sources of traffic. (see [below for nested schema](#nestedatt--items--source_dynamic_objects))
- `source_network_literals` (Attributes Set) Set of objects that represent sources of traffic (literally specified). (see [below for nested schema](#nestedatt--items--source_network_literals))
- `source_network_objects` (Attributes Set) Set of objects that represent sources of traffic (Host, Network, Range, FQDN, Network Group, Country, Continent or Geolocation). (see [below for nested schema](#nestedatt--items--source_network_objects))
- `source_port_literals` (Attributes Set) Set of objects that represent protocol/port (literally specified). (see [below for nested schema](#nestedatt--items--source_port_literals))
- `source_port_objects` (Attributes Set) Set of objects representing source ports associated with the rule. (see [below for nested schema](#nestedatt--items--source_port_objects))
- `source_sgt_objects` (Attributes Set) Set of objects representing the source Security Group Tags (SGT) or ISE Security Group Tags. (see [below for nested schema](#nestedatt--items--source_sgt_objects))
- `source_zones` (Attributes Set) Set of objects representing source Security Zones associated with the access rule. (see [below for nested schema](#nestedatt--items--source_zones))
- `syslog_alert_id` (String) Id of Syslog Alert. Can be set only when send_syslog is true and either `log_connection_begin` or `log_connection_end` is true. If not set, the default syslog configuration in Access Control Policy Logging applies.
- `syslog_severity` (String) Override the Severity of syslog alerts.
  - Choices: `ALERT`, `CRIT`, `DEBUG`, `EMERG`, `ERR`, `INFO`, `NOTICE`, `WARNING`
- `time_range_id` (String) Id of Time Range object applied to the rule.
- `url_categories` (Attributes Set) Set of objects representing the URL Categories associated with the rule. (see [below for nested schema](#nestedatt--items--url_categories))
- `url_literals` (Attributes Set) Set of objects representing the URLs associated with the rule (literally specified). (see [below for nested schema](#nestedatt--items--url_literals))
- `url_objects` (Attributes Set) Set of objects representing the URLs associated with the rule. (see [below for nested schema](#nestedatt--items--url_objects))
- `user_objects` (Attributes Set) User objects. (see [below for nested schema](#nestedatt--items--user_objects))
- `variable_set_id` (String) Id of the Variable Set for the rule action. When not configured, the value the FMC assigns (its default variable set) is kept in state.
- `vlan_tag_literals` (Attributes Set) Set of objects that represent vlan tags (literally specified). (see [below for nested schema](#nestedatt--items--vlan_tag_literals))
- `vlan_tag_objects` (Attributes Set) Set of objects that represent vlan tags or vlan tags group. (see [below for nested schema](#nestedatt--items--vlan_tag_objects))

Read-Only:

- `id` (String) Id of the Access Rule. It is kept across every operation except a re-create of the rule and a move of an `order_group` member (the FMC gives a moved rule a new id).

<a id="nestedatt--items--application_filter_objects"></a>
### Nested Schema for `items.application_filter_objects`

Required:

- `id` (String) Id of the Application Filter.


<a id="nestedatt--items--application_filters"></a>
### Nested Schema for `items.application_filters`

Optional:

- `business_relevances` (Attributes Set) Set of Application Business Relevance levels. (see [below for nested schema](#nestedatt--items--application_filters--business_relevances))
- `categories` (Attributes Set) Set of Application Categories. (see [below for nested schema](#nestedatt--items--application_filters--categories))
- `risks` (Attributes Set) Set of Application Risk levels. (see [below for nested schema](#nestedatt--items--application_filters--risks))
- `tags` (Attributes Set) Set of Application Tags. (see [below for nested schema](#nestedatt--items--application_filters--tags))
- `types` (Attributes Set) Set of Application Types. (see [below for nested schema](#nestedatt--items--application_filters--types))

<a id="nestedatt--items--application_filters--business_relevances"></a>
### Nested Schema for `items.application_filters.business_relevances`

Required:

- `id` (String) Id of the Application Business Relevance level.


<a id="nestedatt--items--application_filters--categories"></a>
### Nested Schema for `items.application_filters.categories`

Required:

- `id` (String) Id of the Application Category.


<a id="nestedatt--items--application_filters--risks"></a>
### Nested Schema for `items.application_filters.risks`

Required:

- `id` (String) Id of the Application Risk level.


<a id="nestedatt--items--application_filters--tags"></a>
### Nested Schema for `items.application_filters.tags`

Required:

- `id` (String) Id of the Application Tag.


<a id="nestedatt--items--application_filters--types"></a>
### Nested Schema for `items.application_filters.types`

Required:

- `id` (String) Id of the Application Type.



<a id="nestedatt--items--applications"></a>
### Nested Schema for `items.applications`

Required:

- `id` (String) Id of the Application.


<a id="nestedatt--items--destination_dynamic_objects"></a>
### Nested Schema for `items.destination_dynamic_objects`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--destination_network_literals"></a>
### Nested Schema for `items.destination_network_literals`

Optional:

- `value` (String) IP address or network in CIDR format.


<a id="nestedatt--items--destination_network_objects"></a>
### Nested Schema for `items.destination_network_objects`

Required:

- `id` (String) Id of the object.
- `type` (String) Type of the object.


<a id="nestedatt--items--destination_port_literals"></a>
### Nested Schema for `items.destination_port_literals`

Required:

- `protocol` (String) IANA protocol number.
- `type` (String) Type of the object.
  - Choices: `PortLiteral`, `ICMPv4PortLiteral`

Optional:

- `icmp_code` (String) ICMP code.
- `icmp_type` (String) ICMP type.
- `port` (String) Port number.


<a id="nestedatt--items--destination_port_objects"></a>
### Nested Schema for `items.destination_port_objects`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--destination_sgt_objects"></a>
### Nested Schema for `items.destination_sgt_objects`

Required:

- `id` (String) Id of the object.
- `name` (String) Name of the object.
- `type` (String) Type of the object.


<a id="nestedatt--items--destination_zones"></a>
### Nested Schema for `items.destination_zones`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--endpoint_device_types"></a>
### Nested Schema for `items.endpoint_device_types`

Required:

- `id` (String) Id of the object.
- `name` (String) Name of the object.
- `type` (String) Type of the object.


<a id="nestedatt--items--source_dynamic_objects"></a>
### Nested Schema for `items.source_dynamic_objects`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--source_network_literals"></a>
### Nested Schema for `items.source_network_literals`

Optional:

- `value` (String) IP address or network in CIDR format.


<a id="nestedatt--items--source_network_objects"></a>
### Nested Schema for `items.source_network_objects`

Required:

- `id` (String) Id of the object.
- `type` (String) Type of the object.


<a id="nestedatt--items--source_port_literals"></a>
### Nested Schema for `items.source_port_literals`

Required:

- `protocol` (String) IANA protocol number.
  - Choices: `6`, `17`

Optional:

- `port` (String) Port number.


<a id="nestedatt--items--source_port_objects"></a>
### Nested Schema for `items.source_port_objects`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--source_sgt_objects"></a>
### Nested Schema for `items.source_sgt_objects`

Required:

- `id` (String) Id of the object.
- `name` (String) Name of the object.
- `type` (String) Type of the object.


<a id="nestedatt--items--source_zones"></a>
### Nested Schema for `items.source_zones`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--url_categories"></a>
### Nested Schema for `items.url_categories`

Optional:

- `id` (String) Id of the object.
- `reputation` (String) Reputation applicable to the URL Category.
  - Choices: `ANY_EXCEPT_UNKNOWN`, `TRUSTED`, `FAVORABLE`, `NEUTRAL`, `QUESTIONABLE`, `UNTRUSTED`, `ANY_AND_UNKNOWN`, `TRUSTED_AND_UNKNOWN`, `FAVORABLE_AND_UNKNOWN`, `NEUTRAL_AND_UNKNOWN`, `QUESTIONABLE_AND_UNKNOWN`, `UNTRUSTED_AND_UNKNOWN`


<a id="nestedatt--items--url_literals"></a>
### Nested Schema for `items.url_literals`

Required:

- `url` (String) URL such as https://www.example.com/app


<a id="nestedatt--items--url_objects"></a>
### Nested Schema for `items.url_objects`

Optional:

- `id` (String) Id of the object.


<a id="nestedatt--items--user_objects"></a>
### Nested Schema for `items.user_objects`

Required:

- `id` (String) Id of the User or User Group object.
- `name` (String) Name of the User or User Group object.
- `realm_id` (String) Id of the Realm the User or User Group belongs to.
- `type` (String) Type of the User or User Group object.
  - Choices: `RealmUser`, `RealmUserGroup`

Optional:

- `realm_name` (String) Name of the Realm the User or User Group belongs to.
- `realm_type` (String) Type of the Realm the User or User Group belongs to.
  - Choices: `Realm`


<a id="nestedatt--items--vlan_tag_literals"></a>
### Nested Schema for `items.vlan_tag_literals`

Optional:

- `end_tag` (String) End of the VLAN tag range.
- `start_tag` (String) Start of the VLAN tag range.


<a id="nestedatt--items--vlan_tag_objects"></a>
### Nested Schema for `items.vlan_tag_objects`

Optional:

- `id` (String) Id of the object.

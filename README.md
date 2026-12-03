[![Tests](https://github.com/mechanize-dk/terraform-provider-fmc/actions/workflows/test.yml/badge.svg)](https://github.com/mechanize-dk/terraform-provider-fmc/actions/workflows/test.yml)


# Terraform FMC Idempotent Provider

> **Minimum FMC version: 10.1.1.** From fork release v2.8.101 the provider refuses to configure against an older FMC (`fmc_mze_access_rules` needs the bulk rule move that FMC 7.6.1 rejects). Use release v2.8.100 or older for an older FMC.

This is a fork of [CiscoDevNet/terraform-provider-fmc](https://github.com/CiscoDevNet/terraform-provider-fmc). The primary addition in this fork is **idempotent resource creation**: when Terraform attempts to create an object that already exists in FMC (e.g. because it was created manually or by a previous run whose state was lost), the provider detects the conflict (HTTP 409, or HTTP 400 with an "already exists" body), looks up the existing object by name, and imports it into state — instead of failing with an error. It solves the following issues:

- **Current FMC objects without terraform state**
  <br>Would normally break the "terraform apply". Now, these objects will trigger a conflict which is handled and imported.
- **FMC rule moves (GUI or API) that assigns a new Id to the rule**
  <br>Would normally break as the old Id would become stale in Terraform state (and the new unknown). This idempotency fix handles this gracefully by letting terraform destroy its current state, then creating without issue. The create triggers a conflict which is handled and imported.
- **Import statements in terraform**
  <br>As conflicts are handled by code, there is no need for import statements. This also fixes objects with no `import` function (like `fmc_access_rules`)

Other than the standard objects, the following bulk objects have also been fixed:
- fmc_network_groups
- fmc_access_rules

The following objects are unchanged by this fix (and are therefore **not** idempotent) mainly due to the fact that they were coded manually in the original provider:
- resource.fmc_device_vtep_policy
- resource.fmc_policy_assignment
- resource.fmc_device_cluster

Other reliability improvements from this fork include transient-error retry on parallel FMC locks, a URL-length fix that prevents HTTP 400 on bulk rule deletes, and duplicate-recovery for `fmc_ftd_manual_nat_rule`. See [PATCHES.md](PATCHES.md) for the full list.

Currently the following resources have been added:

- **fmc_mze_access_rules** *(bulk, keyed access rules for one tenant in a shared policy)*
  <br>Upstream `fmc_access_rules` is an ordered list that deletes and re-creates **every** rule on any change: all rules get new ids, and a failure between the delete and the create leaves the tenant without rules. `fmc_mze_access_rules` is a map keyed by a caller-chosen key instead:
    - A change touches only the rules that changed. New keys are created in bulk, changed keys are updated in place (the id is kept, also on rename) and removed keys are deleted **last**, so a failed apply leaves extra rules, never missing ones.
    - Order is not managed, except inside an **ordered group**: rules sharing an `order_group` are kept in ascending `order_rank` relative to each other, wherever they sit. Only the smallest set of members is moved. The FMC gives a moved rule a new id, which the plan shows together with a warning.
    - Existing `fmc_access_rule` instances can be **imported with no FMC change and every id kept**; the import id is a JSON object mapping each key to its rule id.
    - A rule that already exists under the configured name (for example after an interrupted apply) is adopted instead of failing.

  See [docs/resources/mze_access_rules.md](docs/resources/mze_access_rules.md).

- **fmc_mze_manual_nat_rules** *(bulk, tenant-scoped manual NAT rules)*
  <br>Cooperative ownership lets multiple tenants share one FTD NAT policy without stepping on each other: each resource instance only manages rules in the section (`before_auto`, `after_auto`) that match `match_on` (typically `source_interface_id` = the tenant's security zone) — rules that don't match are ignored. Tenant-chosen `key` per item gives stable identity across plans, so reorders don't thrash. Reuses the fork's duplicate-recovery helper so pre-existing FMC rules are adopted on apply rather than triggering an error.

- **fmc_mze_auto_nat_rules** *(bulk, tenant-scoped auto-NAT / object NAT rules)*
  <br>Same model for auto-NAT. Exposed as an unordered `map(rules)` because FMC orders auto-NAT rules by specificity at runtime — the map key is the tenant identifier. Has its own duplicate-recovery path that searches by `originalNetwork.id` — FMC enforces uniqueness on that field, making it the natural recovery key.

- **fmc_mze_network_groups**
  <br>Is a drop-in replacement for `fmc_network_groups` that handles a dependency problem the FMC has with network group deletion, and that corrects changes made to its groups directly on the FMC:
    - A group **renamed** on the FMC is renamed back in place on the next apply. Its id does not change, so rules referencing it are untouched.
    - **Literals or objects added** to a group on the FMC are removed in place on the next apply.
    - If a group with the configured name **already exists** on the FMC, it is adopted (its id is kept) and its content is overwritten with the configured values in the same apply. A warning names the group and its id.

  The deletion problem:
  When Terraform destroys or replaces a network group that is still referenced by an access-rule (or another group), the FMC rejects the DELETE with HTTP 400. The standard `fmc_network_groups` resource fails with an error, and the network group is left behind in the FMC — requiring manual cleanup.
  This happens in a common Terraform pattern: `fmc_network_groups` has `depends_on = [fmc_access_rules]` to ensure rules are created before groups. The dependency also controls the destroy order — but destroy order is the reverse of create order, so Terraform destroys (or updates) `fmc_network_groups` *before* it updates `fmc_access_rules`. If a rule still holds a reference to a group being deleted, the FMC rejects it.
  Instead of failing, `fmc_mze_network_groups` performs a **soft delete**:
    1. The group is renamed to `__gc_<original-fmc-id>` and its description is set to `GC: was <original-name>` so it remains identifiable in the FMC UI.
    2. Its content is replaced with a single harmless literal (`127.6.6.6`) as the FMC requires at least one member, and a loopback address ensures any access-rule still pointing at it becomes effectively inactive.
    3. Terraform state is updated as if the group was deleted — the apply succeeds.
    4. The renamed group is cleaned up automatically. On each Read of an `fmc_mze_network_groups` resource (i.e. once per resource block per plan/apply), the provider scans all network groups in the FMC for names starting with `__gc_` and attempts to delete them. By that point Terraform has already updated the access-rules, so the reference is gone and the FMC accepts the delete.

## The original provider

The FMC provider provides resources to interact with a Cisco Secure Firewall Management Center (FMC) and Cloud-Delivered FMC (cdFMC) instances. It communicates with FMC via the REST API.

Resources and Data Sources have been tested with the following releases.

| Platform | Version |
| -------- | ------- |
| FMC      | 7.2.11  |
| FMC      | 7.4.7   |
| FMC      | 7.6.5   |
| FMC      | 7.7.12  |
| FMC      | 10.0.1  |
| cdFMC    |         |

Please note that Resources and Data Sources support depends on FMC version.

Documentation: <https://registry.terraform.io/providers/CiscoDevNet/fmc/latest>

## Requirements

- [Terraform](https://www.terraform.io/downloads.html) >= 1.0
- [Go](https://golang.org/doc/install) >= 1.26

## Building The Provider

1. Clone the repository
2. Enter the repository directory
3. Build the provider using the Go `install` command:

```shell
go install
```

## Adding Dependencies

This provider uses [Go modules](https://github.com/golang/go/wiki/Modules).
Please see the Go documentation for the most up to date information about using Go modules.

To add a new dependency `github.com/author/dependency` to your Terraform provider:

```shell
go get github.com/author/dependency
go mod tidy
```

Then commit the changes to `go.mod` and `go.sum`.

## Using the provider

This Terraform Provider is available to install automatically via `terraform init`. If you're building the provider, follow the instructions to
[install it as a plugin.](https://www.terraform.io/docs/plugins/basics.html#installing-a-plugin)
After placing it into your plugins directory, run `terraform init` to initialize it.

Additional documentation, including available resources and their arguments/attributes can be found on the [Terraform documentation website](https://registry.terraform.io/providers/CiscoDevNet/fmc/latest/docs).

## Developing the Provider

If you wish to work on the provider, you'll first need [Go](http://www.golang.org) installed on your machine (see [Requirements](#requirements) above).

To compile the provider, run `go install`. This will build the provider and put the provider binary in the `$GOPATH/bin` directory.

To generate or update documentation, run `go generate`.

## Acceptance tests

Note: Acceptance tests create real resources. You'd need an FMC instance with an administrative user on the default global domain. Make sure the respective environment variables are set: `FMC_USERNAME`, `FMC_PASSWORD`, `FMC_URL`.

A number of test cases use a pre-existing device (e.g. FTDv). If you want your test to be exhaustive, it's recommended to add it manually to your FMC:

  1. SSH onto FTDv and use `configure manager add` followed by `show managers verbose`.
  2. Use FMC web interface -> Device Management -> Add Device.
  3. After the Device is registered, snatch its UUID, e.g. from the "edit" link, and set it on the environment variable `TF_VAR_device_id`.
  4. Optionally, you might want to test registering/unregistering an FTDv device by exporting the `FTD_USERNAME`, `FTD_PASSWORD`, `FTD_ADDR` (the IP address, not a URL this time). This however requires an unregistered FTDv device, so it's not possible to use the device from the above points. You'd need either two separate FTDv devices, or two separate test runs.

Depending on whether the environment is full or partial, the suite of Acceptance tests will
execute all/partial tests:

```shell
make testacc
```

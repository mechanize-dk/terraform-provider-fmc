#!/usr/bin/env bash
# run_test.sh — drift-handling integration test for fmc_mze_network_groups
# (PATCHES.md § Patch 13). Mirrors tests/bulk_nat_tenants/run_test.sh shape.
#
# Scenarios:
#   1  baseline: mixed v4/v6, FQDN-only item (literals = null) -> no diff
#   2  group renamed on FMC          -> in-place rename back, same id
#   3  pre-existing same-name group  -> adopted, content overwritten, warning
#   4  literal added on FMC          -> removed in place, same id
#   5  group deleted on FMC          -> re-created, other ids unchanged
#   6  import by [name1,name2,...]   -> ids unchanged, converges

set -euo pipefail
RED='\033[0;31m'; GREEN='\033[0;32m'; YELLOW='\033[1;33m'; BOLD='\033[1m'; NC='\033[0m'
pass()   { echo -e "${GREEN}✓ $*${NC}"; }
fail()   { echo -e "${RED}✗ $*${NC}"; exit 1; }
info()   { echo -e "${YELLOW}→ $*${NC}"; }
header() { echo -e "\n${BOLD}══ $* ══${NC}"; }

FMC_USERNAME=""; FMC_PASSWORD=""; FMC_URL=""; TERRAFORM_BIN=""
while [[ $# -gt 0 ]]; do
  case $1 in
    -u|--username) FMC_USERNAME="$2"; shift 2 ;;
    -p|--password) FMC_PASSWORD="$2"; shift 2 ;;
    --url) FMC_URL="${2%/}"; shift 2 ;;
    --terraform) TERRAFORM_BIN="$2"; shift 2 ;;
    -h|--help) echo "Usage: $0 -u U -p P --url URL [--terraform PATH]"; exit 0 ;;
    *) fail "Unknown arg: $1" ;;
  esac
done
[[ -z "$FMC_USERNAME" || -z "$FMC_PASSWORD" || -z "$FMC_URL" ]] && fail "missing -u/-p/--url"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(dirname "$(dirname "$SCRIPT_DIR")")"
# shellcheck source=../lib/fmc_api.sh
source "$SCRIPT_DIR/../lib/fmc_api.sh"

case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*) PROVIDER_BIN="$SCRIPT_DIR/terraform-provider-fmc.exe" ;;
  *) PROVIDER_BIN="$SCRIPT_DIR/terraform-provider-fmc" ;;
esac
to_native_path() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else echo "$1"; fi; }
TFRC="$SCRIPT_DIR/dev.tfrc"
TFVARS="$SCRIPT_DIR/groups.auto.tfvars.json"

[[ -z "$TERRAFORM_BIN" ]] && TERRAFORM_BIN="$(command -v terraform 2>/dev/null || true)"
[[ -x "$TERRAFORM_BIN" ]] || fail "terraform not found"
command -v python3 >/dev/null 2>&1 || fail "python3 not found"
terraform() { "$TERRAFORM_BIN" "$@"; }

header "Building provider"
(cd "$REPO_DIR" && go build -o "$PROVIDER_BIN" .) || fail "go build failed"
pass "Provider binary: $PROVIDER_BIN"

cat > "$TFRC" <<TFRC_EOF
provider_installation {
  dev_overrides { "CiscoDevNet/fmc" = "$(to_native_path "$SCRIPT_DIR")" }
  direct {}
}
TFRC_EOF
export TF_CLI_CONFIG_FILE="$(to_native_path "$TFRC")"
export FMC_USERNAME FMC_PASSWORD FMC_URL FMC_INSECURE=true

cd "$SCRIPT_DIR"

PREFIX="tf-mze-drift"
G_PLAIN="$PREFIX-plain"; G_MIX="$PREFIX-v6mix"; G_FQDN="$PREFIX-fqdn-only"
G_OTHER="$PREFIX-other"; G_PRE="$PREFIX-pre"

# ── FMC helpers ──────────────────────────────────────────────────────────────

# Prints "<endpoint> <id> <name>" for every test object on the FMC.
list_leftovers() {
  local endpoint
  for endpoint in object/networkgroups object/fqdns; do
    fmc_api GET "/$endpoint?limit=1000&expanded=true" | python3 -c "
import sys, json
try:
    items = json.load(sys.stdin).get('items', [])
except ValueError as e:
    sys.exit('list_leftovers: FMC returned invalid JSON: %s' % e)
for it in items:
    name = it.get('name', '')
    if name.startswith(sys.argv[2]) or it.get('description', '').startswith('GC: was ' + sys.argv[2]):
        print(sys.argv[1], it['id'], name)
" "$endpoint" "$PREFIX" || return 1
  done
}

# Prints the JSON of the network group with the given id; empty if it is gone.
ng_by_id() {
  local out
  out=$(fmc_api --ok 404 GET "/object/networkgroups/$1") || return 1
  python3 -c "
import sys, json
try:
    g = json.loads(sys.argv[1])
except ValueError:
    sys.exit(0)
if g.get('id'):
    print(json.dumps(g))
" "$out"
}

# Prints one field of a network group: name | description | literals | id.
# literals is printed as a sorted, comma-separated list.
ng_field() {
  local json
  json=$(ng_by_id "$1") || return 1
  python3 -c "
import sys, json
g = json.loads(sys.argv[1]) if sys.argv[1] else {}
field = sys.argv[2]
if field == 'literals':
    print(','.join(sorted(l.get('value', '') for l in g.get('literals', []))))
else:
    print(g.get(field, ''))
" "$json" "$2"
}

# Changes a network group on the FMC out-of-band, the way an operator would.
# Usage: ng_tamper <id> rename <new-name> | ng_tamper <id> addlit <host-ip>
ng_tamper() {
  local id="$1" action="$2" arg="$3" json body
  json=$(ng_by_id "$id") || return 1
  [[ -n "$json" ]] || { echo "ng_tamper: network group $id not found on FMC" >&2; return 1; }
  body=$(python3 -c "
import sys, json
g = json.loads(sys.argv[1]); action, arg = sys.argv[2], sys.argv[3]
b = {'id': g['id'], 'name': g['name'], 'type': 'NetworkGroup'}
for k in ('description', 'overridable'):
    if k in g:
        b[k] = g[k]
if g.get('literals'):
    b['literals'] = [{'type': l['type'], 'value': l['value']} for l in g['literals']]
if g.get('objects'):
    b['objects'] = [{'type': o['type'], 'id': o['id']} for o in g['objects']]
if action == 'rename':
    b['name'] = arg
elif action == 'addlit':
    b.setdefault('literals', []).append({'type': 'Host', 'value': arg})
else:
    sys.exit('ng_tamper: unknown action %s' % action)
print(json.dumps(b))
" "$json" "$action" "$arg") || return 1
  fmc_api PUT "/object/networkgroups/$id" "$body" > /dev/null
}

preflight_cleanup() {
  local leftovers endpoint id name
  leftovers=$(list_leftovers) || fail "pre-flight: could not list FMC objects"
  # Groups first: they are what keeps the FQDN object in use.
  for want in object/networkgroups object/fqdns; do
    while read -r endpoint id name; do
      [[ "$endpoint" == "$want" ]] || continue
      info "pre-flight: removing $endpoint $name"
      fmc_api --ok 404 DELETE "/$endpoint/$id" > /dev/null || fail "pre-flight: could not delete $endpoint $name"
    done <<< "$leftovers"
  done
}

cleanup() {
  local rc=$? ok=1 out leftovers
  info "Cleaning up..."
  cd "$SCRIPT_DIR"
  if [[ -f terraform.tfstate ]]; then
    if ! out=$(terraform destroy -auto-approve -no-color 2>&1); then
      echo "$out" | tail -20
      ok=0
    fi
  fi
  # "terraform state rm" (scenario 6) leaves a timestamped state backup behind.
  rm -f terraform.tfstate terraform.tfstate.backup terraform.tfstate.*.backup .terraform.lock.hcl "$TFVARS" "$PROVIDER_BIN" "$TFRC"
  rm -rf .terraform
  if ! leftovers=$(list_leftovers); then
    ok=0
  elif [[ -n "$leftovers" ]]; then
    echo -e "${RED}Test objects left on the FMC:${NC}"
    echo "$leftovers"
    ok=0
  fi
  if [[ $ok == 1 ]]; then
    pass "Cleanup verified: no test objects left on the FMC"
  else
    echo -e "${RED}✗ Cleanup failed — see above. The next run's pre-flight removes leftovers.${NC}"
    [[ $rc -ne 0 ]] || rc=1
  fi
  exit $rc
}
trap cleanup EXIT

# ── Terraform helpers ────────────────────────────────────────────────────────

# Writes the groups variable. with_pre=1 adds the group scenario 3 adopts.
write_config() {
  local with_pre="${1:-0}"
  python3 -c "
import sys, json
plain, mix, fqdn, other, pre, with_pre = sys.argv[1:7]
groups = {
    plain: {'description': 'tf drift test', 'literals': ['10.250.1.0/24', '10.250.9.9']},
    mix:   {'literals': ['2001:db8::1', '2001:db8:1::/64', '10.250.2.0/24']},
    fqdn:  {'use_fqdn': True},
    other: {'literals': ['10.250.3.0/24']},
}
if with_pre == '1':
    groups[pre] = {'description': 'tf drift test adopted', 'literals': ['10.250.71.0/24']}
try:
    with open(sys.argv[7], 'w') as f:
        json.dump({'groups': groups}, f, indent=2)
except OSError as e:
    sys.exit('write_config: cannot write %s: %s' % (sys.argv[7], e.strerror))
" "$G_PLAIN" "$G_MIX" "$G_FQDN" "$G_OTHER" "$G_PRE" "$with_pre" "$TFVARS" || fail "could not write $TFVARS"
}

# Prints the state id of one group.
state_id() {
  terraform output -json ids | python3 -c "
import sys, json
print(json.load(sys.stdin).get(sys.argv[1], ''))
" "$1"
}

# Prints "name=id" lines for every group in state, sorted.
all_ids() {
  terraform output -json ids | python3 -c "
import sys, json
for k, v in sorted(json.load(sys.stdin).items()):
    print('%s=%s' % (k, v))
"
}

PLAN_OUT=""  # terraform wraps diagnostic text, so tests match the one-line summaries
# Runs terraform plan; stores the output in PLAN_OUT and returns its exit code
# (0 = no changes, 2 = changes).
run_plan() {
  local rc=0
  PLAN_OUT=$(terraform plan -detailed-exitcode -no-color 2>&1) || rc=$?
  [[ $rc -eq 0 || $rc -eq 2 ]] || { echo "$PLAN_OUT" | tail -30; fail "terraform plan failed (exit $rc)"; }
  return $rc
}

expect_no_changes() {
  local rc=0
  run_plan || rc=$?
  [[ $rc -eq 0 ]] || { echo "$PLAN_OUT" | tail -40; fail "$1: expected no changes, plan shows a diff"; }
  pass "$1: plan reports no changes"
}

# Expects a plan that only updates the bulk resource in place.
expect_in_place_update() {
  local rc=0
  run_plan || rc=$?
  [[ $rc -eq 2 ]] || fail "$1: expected a planned change, plan reports no changes"
  grep -q "Plan: 0 to add, 1 to change, 0 to destroy" <<< "$PLAN_OUT" \
    || { echo "$PLAN_OUT" | tail -40; fail "$1: expected exactly one in-place update"; }
  pass "$1: plan shows one in-place update, nothing replaced"
}

APPLY_OUT=""
run_apply() {
  APPLY_OUT=$(terraform apply -auto-approve -no-color 2>&1) \
    || { echo "$APPLY_OUT" | tail -40; fail "$1: terraform apply failed"; }
  pass "$1: apply succeeded"
}

info "Pre-flight cleanup..."
preflight_cleanup
rm -f terraform.tfstate terraform.tfstate.backup
pass "Pre-flight done"

# ─── SCENARIO 1 — baseline ───────────────────────────────────────────────────
header "SCENARIO 1 — baseline (mixed v4/v6, FQDN-only item)"
write_config 0
run_apply "SCENARIO 1"
expect_no_changes "SCENARIO 1"
[[ -z "$(ng_field "$(state_id "$G_FQDN")" literals)" ]] || fail "SCENARIO 1: FQDN-only group has literals on FMC"
pass "SCENARIO 1 CONFIRMED: no perpetual diff for IPv6 host, mixed v4/v6 or literals = null"

# ─── SCENARIO 2 — rename on FMC ──────────────────────────────────────────────
header "SCENARIO 2 — group renamed on FMC"
ID_PLAIN=$(state_id "$G_PLAIN")
IDS_BEFORE=$(all_ids)
ng_tamper "$ID_PLAIN" rename "$PREFIX-renamed-by-hand" || fail "SCENARIO 2: could not rename group on FMC"
[[ "$(ng_field "$ID_PLAIN" name)" == "$PREFIX-renamed-by-hand" ]] || fail "SCENARIO 2: rename did not take effect on FMC"
info "Group $ID_PLAIN renamed on FMC"
expect_in_place_update "SCENARIO 2"
grep -q "Network group renamed outside Terraform" <<< "$PLAN_OUT" || fail "SCENARIO 2: plan does not warn about the rename"
run_apply "SCENARIO 2"
[[ "$(ng_field "$ID_PLAIN" name)" == "$G_PLAIN" ]] || fail "SCENARIO 2: FMC name is '$(ng_field "$ID_PLAIN" name)', want '$G_PLAIN'"
[[ "$(all_ids)" == "$IDS_BEFORE" ]] || fail "SCENARIO 2: group ids changed"
expect_no_changes "SCENARIO 2"
pass "SCENARIO 2 CONFIRMED: name restored on the same id ($ID_PLAIN)"

# ─── SCENARIO 3 — adopt a pre-existing group ─────────────────────────────────
header "SCENARIO 3 — pre-existing group with the same name and other content"
PRE_ID=$(fmc_api POST "/object/networkgroups" \
  "{\"name\":\"$G_PRE\",\"type\":\"NetworkGroup\",\"literals\":[{\"type\":\"Network\",\"value\":\"10.250.70.0/24\"}]}" \
  | python3 -c "import sys,json;print(json.load(sys.stdin).get('id',''))") || fail "SCENARIO 3: could not pre-create group"
[[ -n "$PRE_ID" ]] || fail "SCENARIO 3: FMC returned no id for the pre-created group"
info "Pre-created $G_PRE on FMC (id=$PRE_ID) with literal 10.250.70.0/24"
write_config 1
run_apply "SCENARIO 3"
grep -q "Existing network group adopted and overwritten" <<< "$APPLY_OUT" || { echo "$APPLY_OUT" | tail -30; fail "SCENARIO 3: apply did not warn about the adoption"; }
[[ "$(state_id "$G_PRE")" == "$PRE_ID" ]] || fail "SCENARIO 3: state id '$(state_id "$G_PRE")' is not the pre-existing id '$PRE_ID'"
[[ "$(ng_field "$PRE_ID" literals)" == "10.250.71.0/24" ]] || fail "SCENARIO 3: FMC literals are '$(ng_field "$PRE_ID" literals)', want 10.250.71.0/24"
[[ "$(ng_field "$PRE_ID" description)" == "tf drift test adopted" ]] || fail "SCENARIO 3: FMC description is '$(ng_field "$PRE_ID" description)'"
expect_no_changes "SCENARIO 3"
pass "SCENARIO 3 CONFIRMED: adopted id $PRE_ID, content converged in one apply, warning shown"

# ─── SCENARIO 4 — literal added on FMC ───────────────────────────────────────
header "SCENARIO 4 — literal added on FMC"
ID_OTHER=$(state_id "$G_OTHER"); ID_FQDN=$(state_id "$G_FQDN")
IDS_BEFORE=$(all_ids)
ng_tamper "$ID_OTHER" addlit "10.250.99.99" || fail "SCENARIO 4: could not add literal to $G_OTHER"
ng_tamper "$ID_FQDN" addlit "10.250.99.98" || fail "SCENARIO 4: could not add literal to $G_FQDN"
info "Added a literal to $G_OTHER and to $G_FQDN (literals = null) on FMC"
expect_in_place_update "SCENARIO 4"
run_apply "SCENARIO 4"
[[ "$(ng_field "$ID_OTHER" literals)" == "10.250.3.0/24" ]] || fail "SCENARIO 4: $G_OTHER literals are '$(ng_field "$ID_OTHER" literals)'"
[[ -z "$(ng_field "$ID_FQDN" literals)" ]] || fail "SCENARIO 4: $G_FQDN still has literals '$(ng_field "$ID_FQDN" literals)'"
[[ "$(all_ids)" == "$IDS_BEFORE" ]] || fail "SCENARIO 4: group ids changed"
expect_no_changes "SCENARIO 4"
pass "SCENARIO 4 CONFIRMED: extra literals removed in place, ids unchanged"

# ─── SCENARIO 5 — group deleted on FMC ───────────────────────────────────────
header "SCENARIO 5 — group deleted on FMC"
OTHERS_BEFORE=$(all_ids | grep -v "^$G_OTHER=")
fmc_api DELETE "/object/networkgroups/$ID_OTHER" > /dev/null || fail "SCENARIO 5: could not delete $G_OTHER on FMC"
expect_in_place_update "SCENARIO 5"
run_apply "SCENARIO 5"
NEW_OTHER=$(state_id "$G_OTHER")
[[ -n "$NEW_OTHER" && "$NEW_OTHER" != "$ID_OTHER" ]] || fail "SCENARIO 5: $G_OTHER was not re-created with a new id"
[[ "$(ng_field "$NEW_OTHER" name)" == "$G_OTHER" ]] || fail "SCENARIO 5: re-created group not found on FMC"
[[ "$(all_ids | grep -v "^$G_OTHER=")" == "$OTHERS_BEFORE" ]] || fail "SCENARIO 5: ids of the other groups changed"
expect_no_changes "SCENARIO 5"
pass "SCENARIO 5 CONFIRMED: deleted group re-created ($ID_OTHER -> $NEW_OTHER), other ids unchanged"

# ─── SCENARIO 6 — import ─────────────────────────────────────────────────────
header "SCENARIO 6 — import by [name1,name2,...]"
IDS_BEFORE=$(all_ids)
terraform state rm fmc_mze_network_groups.test > /dev/null || fail "SCENARIO 6: state rm failed"
IMPORT_OUT=$(terraform import -no-color fmc_mze_network_groups.test "[$G_PLAIN,$G_MIX,$G_FQDN,$G_OTHER,$G_PRE]" 2>&1) \
  || { echo "$IMPORT_OUT" | tail -30; fail "SCENARIO 6: terraform import failed"; }
pass "SCENARIO 6: import succeeded"
run_apply "SCENARIO 6"
[[ "$(all_ids)" == "$IDS_BEFORE" ]] || fail "SCENARIO 6: group ids changed across import"
expect_no_changes "SCENARIO 6"
pass "SCENARIO 6 CONFIRMED: import keeps every id and converges"

echo
pass "All scenarios passed."

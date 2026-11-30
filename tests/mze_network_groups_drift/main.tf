# Config for tests/mze_network_groups_drift/run_test.sh.
# The script writes groups.auto.tfvars.json before each scenario.

variable "groups" {
  description = "Network group name => content. use_fqdn adds the test FQDN object as a member."
  type = map(object({
    description = optional(string)
    literals    = optional(list(string))
    use_fqdn    = optional(bool, false)
  }))
}

resource "fmc_fqdn" "test" {
  name           = "tf-mze-drift-fqdn"
  fqdn           = "drift-test.example.com"
  dns_resolution = "IPV4_AND_IPV6"
}

resource "fmc_mze_network_groups" "test" {
  items = {
    for name, g in var.groups : name => {
      description = g.description
      literals    = g.literals == null ? null : [for v in g.literals : { value = v }]
      objects     = g.use_fqdn ? [{ id = fmc_fqdn.test.id }] : null
    }
  }
}

output "ids" {
  value = { for name, item in fmc_mze_network_groups.test.items : name => item.id }
}

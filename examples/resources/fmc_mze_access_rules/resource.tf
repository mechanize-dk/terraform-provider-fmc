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

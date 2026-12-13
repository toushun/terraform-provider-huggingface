data "huggingface_whoami" "me" {}

output "can_admin_example_org" {
  value = lookup(data.huggingface_whoami.me.orgs, "example-org", "") == "admin"
}

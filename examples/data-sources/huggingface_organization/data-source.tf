# Fails the plan unless example-org is an organization: repos below go
# into a namespace known to exist.
data "huggingface_organization" "org" {
  name = "example-org"
}

resource "huggingface_repo" "dataset" {
  organization = data.huggingface_organization.org.name
  name         = "example-dataset"
  type         = "dataset"
}

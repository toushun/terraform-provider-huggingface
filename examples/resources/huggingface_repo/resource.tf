resource "huggingface_repo" "weights" {
  type                 = "model"
  organization         = "example-org"
  name                 = "tiny-model"
  visibility           = "public"
  gated                = "manual"
  discussions_disabled = false
}

resource "huggingface_repo" "demo" {
  type                 = "space"
  organization         = "example-org"
  name                 = "tiny-model-demo"
  space_sdk            = "static"
  visibility           = "protected"
  gated                = "off"
  discussions_disabled = true

  # Lets `terraform destroy` delete the space and its files.
  deletion_protection = false
}

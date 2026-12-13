terraform {
  required_providers {
    huggingface = {
      source = "toushun/huggingface"
    }
  }
}

# The token can also come from the HF_TOKEN environment variable.
provider "huggingface" {
  token = var.hf_token
}

variable "hf_token" {
  type      = string
  sensitive = true
}

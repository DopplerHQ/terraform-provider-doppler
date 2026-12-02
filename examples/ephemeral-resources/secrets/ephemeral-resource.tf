terraform {
  required_version = ">= 1.10"

  required_providers {
    doppler = {
      source = "DopplerHQ/doppler"
    }
    kubernetes = {
      source = "hashicorp/kubernetes"
    }
  }
}

ephemeral "doppler_secrets" "workspace_config" {
  project = "infrastructure"
  config  = "dev"
}

locals {
  workspace_secrets = ephemeral.doppler_secrets.workspace_config.map
}

provider "kubernetes" {
  host  = local.workspace_secrets.KUBERNETES_HOST
  token = local.workspace_secrets.KUBERNETES_TOKEN
}

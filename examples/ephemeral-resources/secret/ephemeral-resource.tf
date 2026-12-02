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

ephemeral "doppler_secret" "kubernetes_token" {
  project = "infrastructure"
  config  = "dev"
  name    = "KUBERNETES_TOKEN"
}

provider "kubernetes" {
  host  = "https://kubernetes.example.com"
  token = ephemeral.doppler_secret.kubernetes_token.value
}

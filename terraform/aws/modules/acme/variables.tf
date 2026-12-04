# Copyright (C) 2026 StackGen, Inc. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# ============================================================================
# ACME Module Variables
# ============================================================================

variable "cluster_name" {
  description = "ClickHouse cluster name (prefixes the IAM user and forms the cert common name *.<cluster_name>.<public_zone_name>)"
  type        = string
}

variable "aws_region" {
  description = "AWS region used by the Route53 DNS-01 challenge provider"
  type        = string
}

variable "public_zone_name" {
  description = "Public Route53 zone the wildcard certificate is issued under (e.g. example.io)"
  type        = string
}

variable "public_zone_id" {
  description = "Route53 public hosted zone id the DNS-01 challenge TXT records are written into"
  type        = string
}

variable "acme_email" {
  description = "Let's Encrypt account contact email"
  type        = string
}

variable "acme_environment" {
  description = "'staging' (default) for high rate limits while testing; 'production' for trusted certs. Only selects the acme_server_url output: the caller sets server_url on its own provider \"acme\" block."
  type        = string
  default     = "staging"

  validation {
    condition     = contains(["staging", "production"], var.acme_environment)
    error_message = "acme_environment must be 'staging' or 'production'."
  }
}

variable "tls_secret_prefix" {
  description = "Secret name prefix for the TLS material in Secrets Manager"
  type        = string
  default     = "clickhouse"
}

variable "allowed_role_arns" {
  description = "IAM role ARNs (writer/reader/keeper/backup) allowed to read the TLS secrets"
  type        = list(string)
  default     = []
}

variable "tags" {
  description = "Tags applied to all module resources"
  type        = map(string)
  default     = {}
}

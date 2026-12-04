# Copyright (C) 2026 StackGen, Inc. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# ============================================================================
# ACME Module Outputs
# ============================================================================

output "tls_certificate_secret_name" {
  description = "Secrets Manager secret name holding the wildcard cert chain"
  value       = aws_secretsmanager_secret.tls_certificate.name
}

output "tls_private_key_secret_name" {
  description = "Secrets Manager secret name holding the cert private key"
  value       = aws_secretsmanager_secret.tls_private_key.name
}

output "tls_ca_certificate_secret_name" {
  description = "Secrets Manager secret name holding the issuer CA"
  value       = aws_secretsmanager_secret.tls_ca_certificate.name
}

output "cert_expiration_date" {
  description = "Certificate expiry (feeds the monitoring module's cert-expiry alarm)"
  value       = acme_certificate.cluster.certificate_not_after
}

output "acme_server_url" {
  description = "ACME directory URL matching acme_environment, for the caller's provider \"acme\" block"
  value       = local.acme_server_url
}

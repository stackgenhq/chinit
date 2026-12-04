# Copyright (C) 2026 StackGen, Inc. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# ============================================================================
# ACME (Let's Encrypt) — wildcard certs for ClickHouse-terminated TLS
# ============================================================================
# Why: Trusted certs terminate on ClickHouse itself
#      (ports 8443/9440) with the NLB as pure TCP passthrough. The ACME
#      provider is cloud-agnostic; the DNS challenge backend is
#      Route53 via an IAM user with change-record-set perms.
# Without it: passthrough mode has no trusted cert; interserver TLS still
#             works with self-signed but clients warn.
# ============================================================================

# Why: The ACME lego client needs static credentials to write the DNS-01 TXT
#      record into Route53. IAM instance roles are not usable from the
#      Terraform operator's machine. A dedicated least-privilege user scoped
#      to change-record-set on the single public zone is the dedicated
#      least-privilege ACME identity.
resource "aws_iam_user" "acme_dns" {
  name = "${var.cluster_name}-acme-dns"

  tags = var.tags
}

resource "aws_iam_access_key" "acme_dns" {
  user       = aws_iam_user.acme_dns.name
  depends_on = [aws_iam_user.acme_dns]
}

# only.
data "aws_iam_policy_document" "acme_dns" {

  statement {
    sid    = "AllowAcmeChallengeRecords"
    effect = "Allow"

    actions = [
      "route53:ChangeResourceRecordSets",
    ]

    resources = [
      "arn:aws:route53:::hostedzone/${var.public_zone_id}",
    ]
  }

  statement {
    sid    = "AllowListTargetZone"
    effect = "Allow"

    actions = [
      "route53:GetChange",
      "route53:GetHostedZone",
      "route53:ListResourceRecordSets",
    ]

    resources = ["*"]
  }
}

resource "aws_iam_user_policy" "acme_dns" {
  name   = "${var.cluster_name}-acme-dns-challenge"
  user   = aws_iam_user.acme_dns.name
  policy = data.aws_iam_policy_document.acme_dns.json
}

resource "tls_private_key" "acme_account" {
  algorithm = "RSA"
  rsa_bits  = 4096
}

resource "acme_registration" "main" {
  account_key_pem = tls_private_key.acme_account.private_key_pem
  email_address   = var.acme_email
}

# Why: Wildcard *.cluster.domain covers every node hostname with one cert so
#      writers/readers/keepers share the same material.
resource "acme_certificate" "cluster" {
  account_key_pem = acme_registration.main.account_key_pem

  common_name = "*.${var.cluster_name}.${var.public_zone_name}"

  subject_alternative_names = [
    "${var.cluster_name}.${var.public_zone_name}"
  ]

  # Why: Staging by default avoids Let's Encrypt production rate limits while
  #      the cluster is being rebuilt repeatedly during development.
  #      Set acme_environment = "production" in tfvars for trusted certs.
  #      The server URL is set on the provider in the root module.
  dns_challenge {
    provider = "route53"

    config = {
      AWS_ACCESS_KEY_ID     = aws_iam_access_key.acme_dns.id
      AWS_SECRET_ACCESS_KEY = aws_iam_access_key.acme_dns.secret
      AWS_REGION            = var.aws_region
      AWS_HOSTED_ZONE_ID    = var.public_zone_id
    }
  }

  depends_on = [aws_iam_user_policy.acme_dns]
}

# ----------------------------------------------------------------------------
# Store ACME certs in Secrets Manager
# ClickHouse nodes fetch cert/key/CA from Secrets Manager at boot via their instance role.
# ----------------------------------------------------------------------------
resource "aws_secretsmanager_secret" "tls_certificate" {
  name                    = "${var.tls_secret_prefix}-tls-certificate"
  description             = "Let's Encrypt wildcard certificate (chain) for ClickHouse ${var.cluster_name}"
  recovery_window_in_days = 7

  tags = var.tags
}

resource "aws_secretsmanager_secret_version" "tls_certificate" {
  secret_id     = aws_secretsmanager_secret.tls_certificate.id
  secret_string = "${acme_certificate.cluster.certificate_pem}${acme_certificate.cluster.issuer_pem}"
}

resource "aws_secretsmanager_secret" "tls_private_key" {
  name                    = "${var.tls_secret_prefix}-tls-private-key"
  description             = "Let's Encrypt private key for ClickHouse ${var.cluster_name}"
  recovery_window_in_days = 7

  tags = var.tags
}

resource "aws_secretsmanager_secret_version" "tls_private_key" {
  secret_id     = aws_secretsmanager_secret.tls_private_key.id
  secret_string = acme_certificate.cluster.private_key_pem
}

resource "aws_secretsmanager_secret" "tls_ca_certificate" {
  name                    = "${var.tls_secret_prefix}-tls-ca-certificate"
  description             = "Let's Encrypt issuer CA for ClickHouse ${var.cluster_name}"
  recovery_window_in_days = 7

  tags = var.tags
}

resource "aws_secretsmanager_secret_version" "tls_ca_certificate" {
  secret_id     = aws_secretsmanager_secret.tls_ca_certificate.id
  secret_string = acme_certificate.cluster.issuer_pem
}

# Why: Instance roles must be able to pull the TLS secrets at bootstrap.
#      Scoped GetSecretValue to exactly the three TLS secret ARNs.
resource "aws_secretsmanager_secret_policy" "tls" {

  secret_arn = aws_secretsmanager_secret.tls_certificate.arn

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowInstanceRolesRead"
      Effect    = "Allow"
      Principal = { AWS = var.allowed_role_arns }
      Action    = ["secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"]
      Resource = [
        aws_secretsmanager_secret.tls_certificate.arn,
        aws_secretsmanager_secret.tls_private_key.arn,
        aws_secretsmanager_secret.tls_ca_certificate.arn,
      ]
    }]
  })
}

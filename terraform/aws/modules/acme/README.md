<!--
  Copyright (C) 2026 StackGen, Inc. All rights reserved.
  SPDX-License-Identifier: Apache-2.0
-->

# `acme` — Let's Encrypt certificates for ClickHouse-terminated TLS

Issues a wildcard certificate `*.<cluster_name>.<public_zone_name>` from
Let's Encrypt with a Route53 DNS-01 challenge. The certificate chain,
private key and issuer CA are stored in Secrets Manager, where the node
instance roles can read them. Pass the secret names to the
`clickhouse`/`chinit` modules' `tls_*_secret_name` inputs.

This is the only AWS module that needs the
[`vancluever/acme`](https://registry.terraform.io/providers/vancluever/acme)
provider. Leave it out and your root needs only `provider "aws"`.

```hcl
# Staging while testing; https://acme-v02.api.letsencrypt.org/directory
# (with acme_environment = "production") for trusted certs.
provider "acme" {
  server_url = "https://acme-staging-v02.api.letsencrypt.org/directory"
}

module "acme" {
  source = "github.com/stackgenhq/chinit//terraform/aws/modules/acme?ref=<release-tag>"

  cluster_name      = "demo"
  aws_region        = "us-west-2"
  public_zone_name  = "example.io"
  public_zone_id    = "Z0123456789ABCDEFGHIJ"
  acme_email        = "ops@example.io"
  acme_environment  = "staging" # "production" for trusted certs
  allowed_role_arns = [aws_iam_role.writer.arn, aws_iam_role.reader.arn]
}
```

The provider block must use a literal URL: the module depends on the
provider, so the provider cannot read `module.acme.acme_server_url`. That
output exists to check that the two agree.

Certificates are issued on `apply`. Feed `cert_expiration_date` into the
monitoring module's `cert_expiration_date` so the expiry alarm reminds you
to re-apply before the certificate lapses.

Moved here from `dns_tls`: callers that set `acme_email`,
`acme_environment`, `tls_secret_prefix` or `allowed_role_arns` on
`dns_tls`, or read its `tls_*_secret_name` outputs, now call this module
for them. Move existing state with `moved`/`tofu state mv`
(`module.dns_tls.aws_iam_user.acme_dns[0]` →
`module.acme.aws_iam_user.acme_dns`, and so on) to avoid re-issuing the
certificate.

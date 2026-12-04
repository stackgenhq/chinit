# Copyright (C) 2026 StackGen, Inc. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

locals {
  # server_url is provider-wide, so it lives on the caller's provider
  # "acme" block; this mapping is exported to keep both in step.
  acme_server_url = var.acme_environment == "production" ? "https://acme-v02.api.letsencrypt.org/directory" : "https://acme-staging-v02.api.letsencrypt.org/directory"
}

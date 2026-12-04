# Copyright (C) 2026 StackGen, Inc. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Example — a minimal chinit cluster on AWS.
#
# Copy this directory as your root, set the two required variables, and:
#   tofu init && tofu apply
#
# golden_ami_id = null resolves the public stackgenhq/chinit golden AMI,
# published to us-west-2. In another region copy it (docs/installation.md)
# or build one from images/aws (packer build …) and pass its id.

provider "aws" {
  region = "us-west-2"
}

module "clickhouse" {
  source = "../.."

  cluster_name  = "demo"
  region        = "us-west-2"
  golden_ami_id = null # auto-resolve the public golden AMI (us-west-2)

  # Fleet shape (defaults shown; every value has a secure default)
  writer_max     = 2
  writer_desired = 2
  reader_max     = 6
  reader_desired = 2
  reader_spot    = 0.5 # half the reader slots above the base on Spot
  keeper_count   = 3
  enable_backup  = true

  # Client ingress: none until you name CIDRs (never an open rule)
  client_cidrs = ["10.0.0.0/16"]

  alert_emails = ["ops@example.com"]

  tags = {
    project = "demo"
  }
}

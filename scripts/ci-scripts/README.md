# Curio CI image

Curio's test jobs run on [RunsOn](https://runs-on.com/) runners in FilOz's AWS account. Those runners boot from a Curio AMI that already has YugabyteDB, PostgreSQL 18 with a Harmony schema template, Lotus and the proof parameters installed, so each test job starts without repeating that setup.

## Files

| File | Role |
| --- | --- |
| [`scripts/ci-scripts/provision-ci-image.sh`](provision-ci-image.sh) | Installs and configures YugabyteDB and PostgreSQL on Ubuntu 24.04 x86_64, loads the Harmony migrations into `itest_template`, and installs Lotus and the proof parameters. |
| [`scripts/ci-scripts/curio.pkr.hcl`](curio.pkr.hcl) | Packer template that launches an EC2 instance, runs the provisioning script, and saves the result as an AMI. |
| [`.github/workflows/build-ami.yml`](../../.github/workflows/build-ami.yml) | Builds and publishes a Curio AMI on manual dispatch and runs daily image maintenance. |
| [`.github/workflows/test-provision-ci-image.yml`](../../.github/workflows/test-provision-ci-image.yml) | Exercises the provisioning script on a stock RunsOn Ubuntu runner when the script or the Harmony migrations change. |
| [`.github/workflows/validate-curio-packer.yml`](../../.github/workflows/validate-curio-packer.yml) | Checks Packer formatting and configuration in PRs without AWS credentials. |
| [`scripts/ci-scripts/maintain-ci-images.py`](maintain-ci-images.py) | Cleans temporary build resources and reports older AMIs and snapshots for review. |
| [`scripts/ci-scripts/test_maintain_ci_images.py`](test_maintain_ci_images.py) | Tests cleanup and reporting with mocked AWS calls in `ci-lint`. |
| [`.github/runs-on.yml`](../../.github/runs-on.yml) | RunsOn repository config. Its `images.curio.ami` value is the AMI the test jobs use. RunsOn requires this exact path; see [repository configuration](https://runs-on.com/docs/runners/labels/#repository-configuration). |

## How an AMI is built

Packer automates creating the private Curio AMI from a RunsOn base image. [`build-ami.yml`](../../.github/workflows/build-ami.yml) runs Packer on a GitHub-hosted runner and provisions the image on a temporary EC2 instance.

1. Run **Build Curio AMI** ([`build-ami.yml`](../../.github/workflows/build-ami.yml)) manually from `main`. GitHub OIDC assumes the AWS IAM role `curio-ami-build` in `filoz-ci`. Its trust policy requires `aud=sts.amazonaws.com` and `sub=repo:filecoin-project/curio:ref:refs/heads/main`. The build requests a 7,200-second session, which is the role's maximum.
2. Packer creates a temporary key pair and a security group that allows SSH only from the runner's public IP.
3. Packer launches an EC2 instance from the latest RunsOn Ubuntu 24.04 base image. Starting from RunsOn's image keeps the agent RunsOn needs to boot the AMI as a runner.
4. Packer copies `provision-ci-image.sh` and the Harmony migrations to the instance over SSH, runs the script, and checks both database services.
5. Packer stops the instance, saves its disk as a private AMI named `filoz-curio-runs-on-<run id>-<attempt>`, and deletes the instance, key pair and security group.
6. The workflow writes the AMI ID to the run summary.

## AWS resource cleanup

Packer normally removes the temporary EC2 instance, security group and key pair. If the build fails or is cancelled, a fallback step in [`build-ami.yml`](../../.github/workflows/build-ami.yml) selects temporary resources with `Project=CurioCI` and the exact build name, including the run ID and attempt. The daily job removes temporary resources whose `CurioBuildStartedAt` tag is more than 24 hours old. Builds and maintenance run one at a time in the same queue. Cleanup waits up to 150 seconds for instances to terminate, then attempts each matching security group and key pair and reports any resources it could not confirm were removed.

The daily job summary lists Curio AMIs and snapshots older than 30 days for review. It excludes AMIs referenced by `main` or open PRs and snapshots still linked to a retained AMI in the build account. Invalid AMI references produce warnings while the report continues. The daily job retains AMIs and snapshots for manual review.

The build IAM role needs `ec2:DescribeKeyPairs` for temporary key-pair discovery and `ec2:DescribeSnapshots` for the retirement report, scoped to `us-west-2`.

## Rolling out a new AMI

Rebuild when CI needs updated packages or proof parameters, when the base image or provisioning script changes, or to refresh the Harmony migrations baked into `itest_template`. The provisioning script uses Lotus to download the 2 KiB and 8 MiB proof parameters. The current AMI can be used across Lotus releases and network upgrades that keep those parameters unchanged.

The `test` matrix and `test-lib-proof` in [`ci.yml`](../../.github/workflows/ci.yml) request `image=curio`. RunsOn resolves this name to `images.curio.ami` in [`.github/runs-on.yml`](../../.github/runs-on.yml). On public repositories, [RunsOn reads that file from the default branch](https://runs-on.com/docs/runners/labels/#repository-configuration), so PR tests still use the AMI on `main`.

1. Update `images.curio.ami` in a PR or run **Build Curio AMI** with `open_or_update_ami_id_pr` enabled. The repository must allow GitHub Actions to create PRs for automatic updates.
2. Compare the proposed ID with the build summary and approve the generated PR's workflows. The `ci-lint` job checks the format of the proposed ID.
3. After merging, check the new CI run on `main`. Confirm that `test` and `test-lib-proof` use the new AMI and pass. Keep the previous AMI available for rollback until verification succeeds.

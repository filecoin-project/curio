# Curio CI image

Curio's test jobs run on [RunsOn](https://runs-on.com/) runners in FilOz's AWS account. Those runners boot from a Curio AMI that already has YugabyteDB, PostgreSQL 18 with a Harmony schema template, Lotus and the proof parameters installed, so each test job starts without repeating that setup.

## Files

| File | Role |
| --- | --- |
| [`scripts/ci-scripts/build-ami.sh`](build-ami.sh) | Installs and configures the CI dependencies on whatever Ubuntu 24.04 x86_64 machine runs it: installs and validates YugabyteDB and PostgreSQL, loads the Harmony migrations into the `itest_template` database, and installs Lotus and the proof parameters. It does not create a machine or an AMI itself. |
| [`scripts/ci-scripts/curio.pkr.hcl`](curio.pkr.hcl) | Packer template that launches an EC2 instance, runs `build-ami.sh` on it, and saves the result as an AMI. |
| [`.github/workflows/build-ami.yml`](../../.github/workflows/build-ami.yml) | Manually triggered workflow that runs Packer and publishes the new AMI ID. |
| [`.github/workflows/test-ami.yml`](../../.github/workflows/test-ami.yml) | Runs `build-ami.sh` on a stock RunsOn Ubuntu runner when the script or the Harmony migrations change, to check that the install steps still work. No AMI is saved. |
| [`.github/runs-on.yml`](../../.github/runs-on.yml) | RunsOn repository config. Its `images.curio.ami` value is the AMI the test jobs use. RunsOn requires this exact path; see [repository configuration](https://runs-on.com/docs/runners/labels/#repository-configuration). |

## How an AMI is built

An AMI is a saved copy of an EC2 instance's disk, so it has to be built on an EC2 instance in the account that will own it. A GitHub-hosted runner is not one, so [`build-ami.yml`](../../.github/workflows/build-ami.yml) uses the runner only to drive Packer:

1. The workflow, run manually from `main`, assumes the AWS build role via GitHub OIDC.
2. Packer creates a temporary key pair and a security group that allows SSH only from the runner's public IP.
3. Packer launches an EC2 instance from the latest RunsOn Ubuntu 24.04 base image. Starting from RunsOn's image keeps the agent RunsOn needs to boot the AMI as a runner.
4. Packer copies `build-ami.sh` and the Harmony migrations to the instance over SSH and runs the script.
5. Packer stops the instance, saves its disk as a private AMI named `filoz-curio-runs-on-<run id>-<attempt>`, and deletes the instance, key pair and security group.
6. The workflow writes the AMI ID to the run summary.

## AWS resource cleanup

TODO: describe how leaked build instances, security groups and key pairs are cleaned up, and how old AMIs and snapshots are retired, citing where each is implemented.

## Rolling out a new AMI

Test jobs take the AMI ID from `images.curio.ami` in [`.github/runs-on.yml`](../../.github/runs-on.yml). The `ci-lint` job in [`ci.yml`](../../.github/workflows/ci.yml) reads that value from the checked-out commit and passes it to RunsOn in each test job's runner label. For example, the `test` matrix job uses:

```yaml
runs-on: runs-on=${{ github.run_id }}-${{ github.run_attempt }}-${{ matrix.test-suite.name }}/env=production/cpu=8/ram=16/family=c6a+c7a/ami=${{ needs.ci-lint.outputs.curio_ami }}/volume=128gb:gp3
```

Reading it from the checkout, rather than through a RunsOn image alias that RunsOn reads from `main`, means a PR that changes the AMI ID runs CI on the new image before it merges. To roll out a new image, change that value in a PR. Running `build-ami.yml` with `open_update_pr` enabled opens or updates that PR automatically.

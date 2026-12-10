from contextlib import redirect_stdout
from datetime import datetime
import importlib.util
import io
import os
from pathlib import Path
import subprocess
import unittest
from unittest.mock import call, patch


spec = importlib.util.spec_from_file_location(
    "maintain_ci_images", Path(__file__).with_name("maintain-ci-images.py"),
)
maintenance = importlib.util.module_from_spec(spec)
spec.loader.exec_module(maintenance)

BUILD = "filoz-curio-runs-on-100-1"
OLD = "2020-01-01T00:00:00+00:00"


def build_resource(name=BUILD, project="CurioCI", started=OLD, **fields):
    return {
        **fields,
        "Tags": [
            {"Key": "Project", "Value": project},
            {"Key": "Name", "Value": name},
            {"Key": "CurioBuildStartedAt", "Value": started},
        ],
    }


class MaintenanceTests(unittest.TestCase):
    def setUp(self):
        self.output = io.StringIO()
        self.enterContext(redirect_stdout(self.output))
        self.enterContext(patch.dict(os.environ, {
            "BUILD_ACCOUNT_ID": "123456789012",
            "GITHUB_REPOSITORY": "filecoin-project/curio",
            "GITHUB_STEP_SUMMARY": "",
        }))
        self.aws = self.enterContext(patch.object(maintenance, "aws"))
        self.account = "123456789012"
        self.instances = []
        self.groups = []
        self.keys = []
        self.images = []
        self.snapshots = []
        self.failures = {}
        self.aws.side_effect = self.aws_response

    def aws_response(self, service, operation, *args, **kwargs):
        failure = self.failures.get(operation)
        if failure is not None:
            raise failure
        return {
            "get-caller-identity": {"Account": self.account},
            "describe-instances": {"Reservations": [{"Instances": self.instances}]},
            "describe-security-groups": {"SecurityGroups": self.groups},
            "describe-key-pairs": {"KeyPairs": self.keys},
            "describe-images": {"Images": self.images},
            "describe-snapshots": {"Snapshots": self.snapshots},
        }.get(operation, {})

    def test_cleanup_rejects_wrong_account(self):
        self.account = "987654321098"
        with self.assertRaisesRegex(SystemExit, "do not match the Curio build account"):
            maintenance.clean_temporary_resources(BUILD, None)
        self.aws.assert_called_once_with("sts", "get-caller-identity")

    def test_cleanup_limits_deletion_to_the_requested_build(self):
        self.instances = [
            build_resource(InstanceId="i-ours", State={"Name": "running"}),
            build_resource(project="Other", InstanceId="i-other", State={"Name": "running"}),
        ]
        self.groups = [
            build_resource(GroupId="sg-ours"),
            build_resource("filoz-curio-runs-on-100-2", GroupId="sg-other-attempt"),
        ]
        self.keys = [
            build_resource(KeyPairId="key-ours"),
            build_resource("filoz-curio-runs-on-unrelated", KeyPairId="key-unrelated"),
        ]

        maintenance.clean_temporary_resources(BUILD, None)

        self.assertEqual(self.aws.call_args_list[2:4], [
            call("ec2", "terminate-instances", "--instance-ids", "i-ours", timeout=30),
            call("ec2", "wait", "instance-terminated", "--instance-ids", "i-ours", timeout=150),
        ])
        self.assertEqual(
            [invocation.args[-1] for invocation in self.aws.call_args_list
             if invocation.args[1].startswith("delete-")],
            ["sg-ours", "key-ours"],
        )

    def test_daily_cleanup_only_deletes_build_resources_older_than_cutoff(self):
        cutoff = datetime.fromisoformat("2026-12-01T12:00:00+00:00")
        self.groups = [
            build_resource("filoz-curio-runs-on-99-2", GroupId="sg-old"),
            build_resource(started=cutoff.isoformat(), GroupId="sg-at-cutoff"),
            build_resource(started="2026-12-02T09:00:00+00:00", GroupId="sg-recent"),
            build_resource(started="2020-01-01T00:00:00", GroupId="sg-no-timezone"),
            build_resource(started="invalid", GroupId="sg-invalid"),
        ]

        maintenance.clean_temporary_resources(f"{maintenance.BUILD_PREFIX}*", cutoff)

        self.assertEqual(
            [invocation.args[-1] for invocation in self.aws.call_args_list
             if invocation.args[1] == "delete-security-group"],
            ["sg-old"],
        )

    def test_waiter_timeout_still_cleans_security_groups_and_keys(self):
        self.instances = [build_resource(InstanceId="i-stuck", State={"Name": "shutting-down"})]
        self.groups = [build_resource(GroupId="sg-ours")]
        self.keys = [build_resource(KeyPairId="key-ours")]
        self.failures["wait"] = subprocess.TimeoutExpired("aws ec2 wait", 150)

        with self.assertRaisesRegex(SystemExit, "i-stuck"):
            maintenance.clean_temporary_resources(BUILD, None)

        self.assertEqual(
            [invocation.args[1] for invocation in self.aws.call_args_list],
            ["get-caller-identity", "describe-instances", "wait", "describe-security-groups",
             "delete-security-group", "describe-key-pairs", "delete-key-pair"],
        )
        self.assertIn(
            call("ec2", "wait", "instance-terminated", "--instance-ids", "i-stuck", timeout=150),
            self.aws.call_args_list,
        )

    def test_failed_termination_and_group_deletion_still_clean_keys(self):
        self.instances = [build_resource(InstanceId="i-stuck", State={"Name": "running"})]
        self.groups = [build_resource(GroupId="sg-stuck")]
        self.keys = [build_resource(KeyPairId="key-ours")]
        for operation in ("terminate-instances", "delete-security-group"):
            self.failures[operation] = subprocess.CalledProcessError(1, ["aws", "ec2", operation])

        with self.assertRaisesRegex(SystemExit, "i-stuck, sg-stuck"):
            maintenance.clean_temporary_resources(BUILD, None)

        self.aws.assert_called_with("ec2", "delete-key-pair", "--key-pair-id", "key-ours")

    def test_invalid_pr_configs_do_not_prevent_reading_other_ami_references(self):
        config = ".github/runs-on.yml"
        read_responses = [
            "11\n12\n13\n",
            config, "images: {curio: {ami: ami-a}}",
            config, "images: {curio: {}}",
            config, "images: {curio: {ami: invalid}}",
            config, "images: {curio: {ami: ami-b}}",
        ]
        run = subprocess.run

        def run_command(args, **kwargs):
            if args[0] == "git":
                return subprocess.CompletedProcess(args, 0)
            return run(args, **kwargs)

        with (
            patch.object(subprocess, "check_output", side_effect=read_responses),
            patch.object(subprocess, "run", side_effect=run_command),
        ):
            self.assertEqual(maintenance.referenced_amis(), {"ami-a", "ami-b"})

        self.assertIn("::warning::Skipping invalid Curio AMI ID in refs/curio-ami-review/pull/11/head", self.output.getvalue())
        self.assertIn("::warning::Skipping invalid Curio AMI ID in refs/curio-ami-review/pull/12/head", self.output.getvalue())

    def test_report_excludes_referenced_amis_and_snapshots_of_retained_images(self):
        for name in ("candidate", "referenced", "shared"):
            self.images.append(build_resource(
                Name=BUILD, ImageId=f"ami-{name}", State="available", CreationDate=OLD,
                BlockDeviceMappings=[{"Ebs": {"SnapshotId": f"snap-{name}"}}],
                project="Other" if name == "shared" else "CurioCI",
            ))
            self.snapshots.append(build_resource(
                SnapshotId=f"snap-{name}", State="completed", StartTime=OLD,
            ))

        with patch.object(maintenance, "referenced_amis", return_value={"ami-referenced"}):
            maintenance.report_retirement_candidates()

        self.assertIn("- AMIs: ami-candidate\n- Snapshots: snap-candidate\n", self.output.getvalue())
        self.assertEqual(
            [invocation.args[1] for invocation in self.aws.call_args_list],
            ["describe-images", "describe-snapshots"],
        )


if __name__ == "__main__":
    unittest.main()

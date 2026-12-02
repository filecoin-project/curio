#!/usr/bin/env python3
"""Clean temporary Curio Packer resources and report image retirement candidates."""

import argparse
from datetime import UTC, datetime, timedelta
import json
import os
import re
import subprocess


BUILD_PREFIX = "filoz-curio-runs-on-"
BUILD_NAME = re.compile(rf"{BUILD_PREFIX}[0-9]+-[0-9]+")
IMAGE_CONFIG = ".github/runs-on.yml"


def aws(*args, timeout=None):
    output = subprocess.check_output(
        ["aws", "--region", os.environ["BUILD_REGION"], "--output", "json", *args],
        text=True, timeout=timeout,
    )
    return json.loads(output) if output else {}


def tags(resource):
    return {tag["Key"]: tag["Value"] for tag in resource.get("Tags", [])}


def is_build_resource(resource, name, cutoff):
    resource_tags = tags(resource)
    resource_name = resource_tags.get("Name", "")
    if resource_tags.get("Project") != "CurioCI" or not BUILD_NAME.fullmatch(resource_name):
        return False
    if name != f"{BUILD_PREFIX}*" and resource_name != name:
        return False
    if cutoff is None:
        return True

    try:
        started = datetime.fromisoformat(resource_tags.get("CurioBuildStartedAt", ""))
    except ValueError:
        return False
    return started.tzinfo is not None and started < cutoff


def clean_temporary_resources(name, cutoff):
    if aws("sts", "get-caller-identity")["Account"] != os.environ["BUILD_ACCOUNT_ID"]:
        raise SystemExit("AWS credentials do not match the Curio build account.")

    filters = ["Name=tag:Project,Values=CurioCI", f"Name=tag:Name,Values={name}"]
    reservations = aws(
        "ec2", "describe-instances", "--filters", *filters,
        "Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down",
    )["Reservations"]
    instances = [
        instance for reservation in reservations for instance in reservation["Instances"]
        if is_build_resource(instance, name, cutoff)
    ]
    instance_ids = [
        instance["InstanceId"] for instance in instances
        if instance["State"]["Name"] != "shutting-down"
    ]
    failed_resources = set()
    if instance_ids:
        print(f"Terminating temporary build instances: {', '.join(instance_ids)}", flush=True)
        try:
            aws("ec2", "terminate-instances", "--instance-ids", *instance_ids, timeout=30)
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            failed_resources.update(instance_ids)

    # Leave time for security group and key pair cleanup in the fallback step.
    waiting_ids = [instance["InstanceId"] for instance in instances]
    if waiting_ids:
        try:
            aws("ec2", "wait", "instance-terminated", "--instance-ids", *waiting_ids, timeout=150)
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            print(f"Could not confirm instance termination: {', '.join(waiting_ids)}", flush=True)
            failed_resources.update(waiting_ids)

    for group in aws("ec2", "describe-security-groups", "--filters", *filters)["SecurityGroups"]:
        if is_build_resource(group, name, cutoff):
            group_id = group["GroupId"]
            print(f"Removing temporary security group: {group_id}", flush=True)
            try:
                aws("ec2", "delete-security-group", "--group-id", group_id)
            except subprocess.CalledProcessError:
                failed_resources.add(group_id)

    for key in aws("ec2", "describe-key-pairs", "--filters", *filters)["KeyPairs"]:
        if is_build_resource(key, name, cutoff):
            key_id = key["KeyPairId"]
            print(f"Removing temporary key pair: {key_id}", flush=True)
            try:
                aws("ec2", "delete-key-pair", "--key-pair-id", key_id)
            except subprocess.CalledProcessError:
                failed_resources.add(key_id)

    if failed_resources:
        raise SystemExit(f"Could not confirm removal of temporary build resources: {', '.join(sorted(failed_resources))}")


def referenced_amis():
    repo = os.environ["GITHUB_REPOSITORY"]
    pr_numbers = subprocess.check_output(
        ["gh", "api", "--paginate", f"repos/{repo}/pulls?state=open", "--jq", ".[].number"],
        text=True,
    ).split()
    refs = ["refs/heads/main", *(f"refs/pull/{number}/head" for number in pr_numbers)]
    local_refs = [f"refs/curio-ami-review/{ref.removeprefix('refs/')}" for ref in refs]
    refspecs = "".join(f"+{source}:{target}\n" for source, target in zip(refs, local_refs))
    subprocess.run(
        ["git", "fetch", "--no-tags", "--depth=1", "--stdin", "origin"],
        input=refspecs, text=True, check=True,
    )

    protected = set()
    # Read the config as data from Git objects. Never check out an open PR here.
    for ref in local_refs:
        if not subprocess.check_output(
            ["git", "ls-tree", "--name-only", ref, "--", IMAGE_CONFIG], text=True,
        ).strip():
            continue
        config = subprocess.check_output(["git", "show", f"{ref}:{IMAGE_CONFIG}"], text=True)
        result = subprocess.run(
            ["yq", "-er", '.images.curio.ami | select(tag == "!!str")', "-"],
            input=config, capture_output=True, text=True,
        )
        ami_id = result.stdout.strip()
        if result.returncode != 0 or not re.fullmatch(r"ami-[a-f0-9]+", ami_id):
            print(f"::warning::Skipping invalid Curio AMI ID in {ref}:{IMAGE_CONFIG}.", flush=True)
            continue
        protected.add(ami_id)
    return protected


def report_retirement_candidates():
    protected = referenced_amis()
    cutoff = datetime.now(UTC) - timedelta(days=30)
    images = aws(
        "ec2", "describe-images", "--owners", "self", "--include-deprecated", "--include-disabled",
    )["Images"]
    candidates = {
        image["ImageId"] for image in images
        if tags(image).get("Project") == "CurioCI"
        and BUILD_NAME.fullmatch(image.get("Name", ""))
        and image["ImageId"] not in protected
        and image["State"] == "available"
        and datetime.fromisoformat(image["CreationDate"]) < cutoff
    }
    retained_snapshots = {
        device["Ebs"]["SnapshotId"] for image in images if image["ImageId"] not in candidates
        for device in image.get("BlockDeviceMappings", [])
        if device.get("Ebs", {}).get("SnapshotId")
    }
    snapshots = aws(
        "ec2", "describe-snapshots", "--owner-ids", "self", "--filters",
        "Name=tag:Project,Values=CurioCI", f"Name=tag:Name,Values={BUILD_PREFIX}*",
    )["Snapshots"]
    snapshot_candidates = {
        snapshot["SnapshotId"] for snapshot in snapshots
        if BUILD_NAME.fullmatch(tags(snapshot).get("Name", ""))
        and snapshot["SnapshotId"] not in retained_snapshots
        and snapshot["State"] == "completed"
        and datetime.fromisoformat(snapshot["StartTime"]) < cutoff
    }
    report = (
        "### Curio image retirement candidates (report only)\n\n"
        f"- AMIs: {', '.join(sorted(candidates)) or 'none'}\n"
        f"- Snapshots: {', '.join(sorted(snapshot_candidates)) or 'none'}\n"
    )
    print(report)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as stream:
            stream.write(report)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=("clean-run", "clean-stale", "report"))
    parser.add_argument("build_id", nargs="?")
    args = parser.parse_args()
    if args.operation == "clean-run":
        if not re.fullmatch(r"[0-9]+-[0-9]+", args.build_id or ""):
            parser.error("clean-run requires a run ID and attempt in the form <id>-<attempt>")
        clean_temporary_resources(f"{BUILD_PREFIX}{args.build_id}", None)
    elif args.build_id:
        parser.error("only clean-run takes a build ID")
    elif args.operation == "clean-stale":
        clean_temporary_resources(f"{BUILD_PREFIX}*", datetime.now(UTC) - timedelta(days=1))
    else:
        report_retirement_candidates()


if __name__ == "__main__":
    main()

"""Resolve and verify OCI provider platforms without executing package binaries."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


ELF_MACHINE = {"linux/amd64": 62, "linux/arm64": 183}


def docker(*args):
    return subprocess.check_output(["docker", *args])


def resolve(image, platforms):
    raw = docker("buildx", "imagetools", "inspect", "--raw", image)
    manifest = json.loads(raw)
    if "manifests" not in manifest:
        # Single-platform builds may push a bare manifest. Pin its exact bytes
        # and check the actual architecture after pulling it.
        if len(platforms) != 1 or "config" not in manifest:
            raise ValueError(f"{image}: expected an index for {platforms}")
        return {platforms[0]: "sha256:" + hashlib.sha256(raw).hexdigest()}

    digests = {}
    for entry in manifest["manifests"]:
        if entry.get("annotations", {}).get("vnd.docker.reference.type") == "attestation-manifest":
            continue
        target = entry["platform"]
        platform = f"{target['os']}/{target['architecture']}"
        if platform in digests:
            raise ValueError(f"{image}: duplicate {platform} manifest")
        digests[platform] = entry["digest"]
    if set(digests) != set(platforms):
        raise ValueError(f"{image}: expected {platforms}, found {list(digests)}")
    return digests


def layers(image, platform):
    info = json.loads(docker("image", "inspect", image))[0]
    actual = f"{info['Os']}/{info['Architecture']}"
    if actual != platform:
        raise ValueError(f"{image}: expected {platform}, found {actual}")
    return info["RootFS"]["Layers"]


def sha256(path):
    with path.open("rb") as binary:
        return hashlib.file_digest(binary, "sha256").hexdigest()


def verify_binary(image, platform, expected):
    if not expected.is_file():
        raise ValueError(f"{image}: missing {platform} build output {expected}")
    # Copy from a stopped container so no emulation or provider credentials are needed.
    container = docker("create", "--pull=never", "--platform", platform, image).decode().strip()
    try:
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "provider"
            docker("cp", f"{container}:/usr/local/bin/provider", str(path))
            with path.open("rb") as binary:
                header = binary.read(20)
            machine = int.from_bytes(header[18:20], "little")
            if header[:6] != b"\x7fELF\x02\x01" or machine != ELF_MACHINE[platform]:
                raise ValueError(f"{image}: provider executable does not match {platform}")
            # The family image already contains a provider at this path. Its
            # architecture alone cannot tell us whether the service replaced it.
            if sha256(path) != sha256(expected):
                raise ValueError(f"{image}: {platform} provider SHA-256 does not match {expected}")
    finally:
        docker("rm", "-v", container)


def pull(image, platform, digest):
    # Tagging the shared index after pull --platform can alias both local
    # tags to the host architecture with Docker's containerd image store.
    ref = f"{image.rsplit(':', 1)[0]}@{digest}"
    docker("pull", "--platform", platform, ref)
    return ref


def verify(image, platforms, binary_name, family_layers=None):
    digests = resolve(image, platforms)
    for platform, digest in digests.items():
        ref = pull(image, platform, digest)
        actual = layers(ref, platform)
        if family_layers is not None:
            base = family_layers[platform]
            if actual[:len(base)] != base:
                raise ValueError(f"{image}: wrong family layers for {platform}")
        expected = Path("_output/bin") / platform.replace("/", "_") / binary_name
        verify_binary(ref, platform, expected)
        print(f"Verified {image} {platform} {digest}", flush=True)
    return digests


def prepare(family, platforms, digests):
    if set(digests) != set(platforms):
        raise ValueError(f"{family}: missing or unexpected family platforms: {list(digests)}")
    for platform, digest in digests.items():
        ref = pull(family, platform, digest)
        tag = f"{family}-{platform.split('/')[1]}"
        docker("tag", ref, tag)
        layers(tag, platform)
        print(f"Prepared {tag} from {ref}", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["family", "prepare", "services"])
    args = parser.parse_args()
    family = os.environ["FAMILY_BASE_IMAGE"]
    platforms = [p.replace("_", "/") for p in os.environ["INPUT_PLATFORM"].split()]
    if args.action == "prepare":
        prepare(family, platforms, json.loads(os.environ["FAMILY_DIGESTS"]))
        return
    if args.action == "family":
        digests = verify(family, platforms, "config")
        with open(os.environ["GITHUB_OUTPUT"], "a") as output:
            print(f"image={family}", file=output)
            print(f"digests={json.dumps(digests)}", file=output)
        return

    family_layers = {p: layers(f"{family}-{p.split('/')[1]}", p) for p in platforms}
    registry, version = family.rsplit("/", 1)[0], family.rsplit(":", 1)[1]
    for service in os.environ["PACKAGES_BATCH"].split(","):
        # Match the monolith repository override in build/makelib/subpackage.mk.
        repository = "provider-oci" if service == "monolith" else f"provider-oci-{service}"
        verify(f"{registry}/{repository}:{version}", platforms, service, family_layers)


if __name__ == "__main__":
    try:
        main()
    except ValueError as error:
        sys.exit(str(error))

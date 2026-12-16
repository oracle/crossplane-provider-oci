import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import call, patch

import package_platforms as packages


FAMILY = "ghcr.io/oracle/provider-family-oci:v1"
PLATFORMS = ["linux/amd64", "linux/arm64"]


def index(*architectures):
    return json.dumps({"manifests": [
        {"platform": {"os": "linux", "architecture": arch}, "digest": f"sha256:{arch}"}
        for arch in architectures
    ]}).encode()


@patch.object(packages, "docker")
class PackagePlatformsTest(unittest.TestCase):
    def test_monolith_and_service_use_their_published_repositories(self, docker):
        env = {
            "FAMILY_BASE_IMAGE": FAMILY,
            "INPUT_PLATFORM": "linux_arm64",
            "PACKAGES_BATCH": "monolith,objectstorage",
        }
        docker.return_value = b'[{"Os":"linux","Architecture":"arm64","RootFS":{"Layers":["arm"]}}]'
        with (
            patch.dict("os.environ", env),
            patch("sys.argv", ["package_platforms.py", "services"]),
            patch.object(packages, "verify") as verify,
        ):
            packages.main()

        platforms = ["linux/arm64"]
        layers = {"linux/arm64": ["arm"]}
        self.assertEqual(verify.call_args_list, [
            call("ghcr.io/oracle/provider-oci:v1", platforms, "monolith", layers),
            call("ghcr.io/oracle/provider-oci-objectstorage:v1", platforms, "objectstorage", layers),
        ])

    def test_tag_child_digests_even_when_index_order_is_reversed(self, docker):
        docker.return_value = index("arm64", "amd64")
        digests = packages.resolve(FAMILY, PLATFORMS)
        docker.side_effect = [
            b"", b"", b'[{"Os":"linux","Architecture":"arm64","RootFS":{"Layers":["arm"]}}]',
            b"", b"", b'[{"Os":"linux","Architecture":"amd64","RootFS":{"Layers":["amd"]}}]',
        ]
        packages.prepare(FAMILY, PLATFORMS, digests)
        for arch in ("amd64", "arm64"):
            ref = f"ghcr.io/oracle/provider-family-oci@sha256:{arch}"
            docker.assert_has_calls([
                call("pull", "--platform", f"linux/{arch}", ref),
                call("tag", ref, f"{FAMILY}-{arch}"),
                call("image", "inspect", f"{FAMILY}-{arch}"),
            ])

    def test_reject_duplicate_missing_or_unexpected_platform(self, docker):
        for archs in [("amd64", "amd64"), ("arm64",), ("amd64", "arm64", "s390x")]:
            with self.subTest(archs=archs), self.assertRaises(ValueError):
                docker.return_value = index(*archs)
                packages.resolve(FAMILY, PLATFORMS)

    def test_single_manifest_is_pinned_and_never_satisfies_dual_build(self, docker):
        raw = b'{"config": {}, "layers": []}'
        docker.return_value = raw
        for platform in PLATFORMS:
            self.assertEqual(packages.resolve(FAMILY, [platform]),
                             {platform: "sha256:" + hashlib.sha256(raw).hexdigest()})
        with self.assertRaises(ValueError):
            packages.resolve(FAMILY, PLATFORMS)

    def test_reject_wrong_local_tag_before_packaging(self, docker):
        docker.side_effect = [b"", b"", b'[{"Os":"linux","Architecture":"amd64"}]']
        with self.assertRaisesRegex(ValueError, "expected linux/arm64"):
            packages.prepare(FAMILY, ["linux/arm64"], {"linux/arm64": "sha256:arm64"})

    def test_reject_mixed_family_layers_even_if_config_matches(self, docker):
        docker.side_effect = [
            index("arm64"), b"",
            b'[{"Os":"linux","Architecture":"arm64","RootFS":{"Layers":["amd","service"]}}]',
        ]
        with self.assertRaisesRegex(ValueError, "wrong family layers"):
            packages.verify("example/service:v1", ["linux/arm64"], "service", {"linux/arm64": ["arm"]})

    def test_verify_uses_the_build_for_each_platform(self, docker):
        docker.side_effect = [
            index("amd64", "arm64"),
            b"", b'[{"Os":"linux","Architecture":"amd64","RootFS":{"Layers":["amd"]}}]',
            b"", b'[{"Os":"linux","Architecture":"arm64","RootFS":{"Layers":["arm"]}}]',
        ]
        with patch.object(packages, "verify_binary") as check:
            packages.verify("example/service:v1", PLATFORMS, "objectstorage")
        self.assertEqual(check.call_args_list, [
            call("example/service@sha256:amd64", "linux/amd64", Path("_output/bin/linux_amd64/objectstorage")),
            call("example/service@sha256:arm64", "linux/arm64", Path("_output/bin/linux_arm64/objectstorage")),
        ])

    def test_missing_build_output_fails_before_container_creation(self, docker):
        with tempfile.TemporaryDirectory() as directory:
            with self.assertRaisesRegex(ValueError, "missing linux/amd64 build output"):
                packages.verify_binary(FAMILY, "linux/amd64", Path(directory) / "config")
        docker.assert_not_called()

    def test_verify_executable_and_remove_stopped_container(self, docker):
        header = b"\x7fELF\x02\x01" + bytes(12) + b"\xb7\x00"
        contents = header + b"objectstorage"

        def fake_docker(command, *args):
            if command == "create":
                return b"container-id\n"
            if command == "cp":
                Path(args[-1]).write_bytes(contents)

        docker.side_effect = fake_docker
        with tempfile.TemporaryDirectory() as directory:
            expected = Path(directory) / "objectstorage"
            expected.write_bytes(contents)
            packages.verify_binary("example/service:v1", "linux/arm64", expected)
            with self.assertRaisesRegex(ValueError, "executable"):
                packages.verify_binary("example/service:v1", "linux/amd64", expected)
            # Identical ELF headers and lengths must not hide a different executable.
            for wrong_binary in (b"config", b"compute"):
                with self.subTest(binary=wrong_binary), self.assertRaisesRegex(ValueError, "SHA-256"):
                    contents = header + wrong_binary.ljust(len(b"objectstorage"), b"\0")
                    packages.verify_binary("example/service:v1", "linux/arm64", expected)
        self.assertEqual(docker.call_args_list.count(call("rm", "-v", "container-id")), 4)

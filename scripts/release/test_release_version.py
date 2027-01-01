#!/usr/bin/env python3

import importlib.util
from pathlib import Path
import unittest

spec = importlib.util.spec_from_file_location(
    "release_version", Path(__file__).resolve().parent / "release_version.py"
)
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)


class CheckTest(unittest.TestCase):
    def test_first_release(self):
        self.assertEqual(
            {"version": "0.24.0", "tag": "v0.24.0", "prerelease": "false", "previous_tag": "", "notes_tag": ""},
            release.check(["v-not-a-release"], "0.24.0"),
        )

    def test_leading_v_is_optional(self):
        self.assertEqual("v0.24.0", release.check([], "v0.24.0")["tag"])

    def test_release_candidate_notes_start_at_the_previous_release(self):
        result = release.check(["v0.24.0"], "1.0.0-rc.1")
        self.assertEqual(("true", "v0.24.0"), (result["prerelease"], result["previous_tag"]))
        self.assertEqual("v1.0.0-rc.1", release.check(["v0.24.0", "v1.0.0-rc.1"], "1.0.0-rc.2")["previous_tag"])

    def test_stable_notes_start_at_the_previous_stable_release(self):
        tags = ["v0.24.0", "v1.0.0-rc.1", "v1.0.0-rc.2"]
        self.assertEqual("v0.24.0", release.check(tags, "1.0.0")["previous_tag"])

    # A Saturday patch must not shrink Sunday's notes to one day, and the check
    # for new commits still has to start at that patch.
    def test_weekly_notes_cover_the_patch_releases_in_between(self):
        tags = ["v0.24.0", "v0.25.0", "v0.25.1", "v0.25.2"]
        weekly = release.check(tags, "0.26.0")
        self.assertEqual(("v0.25.0", "v0.25.2"), (weekly["notes_tag"], weekly["previous_tag"]))
        self.assertEqual("v0.25.2", release.check(tags, "0.25.3")["notes_tag"])

    def test_release_candidates_sort_numerically(self):
        tags = [f"v1.0.0-rc.{n}" for n in range(1, 10)]
        self.assertEqual("v1.0.0-rc.9", release.check(tags, "1.0.0-rc.10")["previous_tag"])

    def test_betas_sort_before_release_candidates(self):
        result = release.check(["v0.24.0", "v1.0.0-beta.9"], "1.0.0-beta.10")
        self.assertEqual(("true", "v1.0.0-beta.9"), (result["prerelease"], result["previous_tag"]))
        self.assertEqual("v1.0.0-beta.10", release.check(["v1.0.0-beta.10"], "1.0.0-rc.1")["previous_tag"])
        with self.assertRaisesRegex(release.ReleaseError, "older than"):
            release.check(["v1.0.0-rc.1"], "1.0.0-beta.11")
        self.assertEqual("v0.24.0", release.check(["v0.24.0", "v1.0.0-beta.1", "v1.0.0-rc.1"], "1.0.0")["previous_tag"])

    def test_refuses_bad_versions(self):
        for version in ["1.0", "1.0.0-RC1", "1.0.0-alpha.1", "1.0.0-beta", "1.0.0-beta.0", "1.0.0-rc.0", "01.0.0"]:
            with self.subTest(version), self.assertRaisesRegex(release.ReleaseError, "look like"):
                release.check([], version)

    def test_refuses_existing_and_older_versions(self):
        with self.assertRaisesRegex(release.ReleaseError, "already exists"):
            release.check(["v0.24.0"], "0.24.0")
        with self.assertRaisesRegex(release.ReleaseError, "older than"):
            release.check(["v1.0.0-rc.1"], "0.25.0")
        with self.assertRaisesRegex(release.ReleaseError, "older than"):
            release.check(["v1.0.0"], "1.0.0-rc.3")


class DockerTagsTest(unittest.TestCase):
    def test_zero_releases_move_latest(self):
        self.assertEqual(["0.24.0", "0.24", "latest"], release.docker_tags([], "0.24.0"))
        self.assertEqual(["0.25.0", "0.25", "latest"], release.docker_tags(["v0.24.0"], "0.25.0"))

    def test_one_zero_release_candidates_move_latest(self):
        self.assertEqual(["1.0.0-rc.1", "latest"], release.docker_tags(["v0.24.0"], "1.0.0-rc.1"))
        self.assertEqual(["1.0.0-rc.2", "latest"], release.docker_tags(["v0.24.0", "v1.0.0-rc.1"], "1.0.0-rc.2"))

    def test_one_zero_betas_move_latest(self):
        self.assertEqual(["1.0.0-beta.1", "latest"], release.docker_tags([], "1.0.0-beta.1"))
        self.assertEqual(["1.0.0-beta.2", "latest"], release.docker_tags(["v0.24.0", "v1.0.0-beta.1"], "1.0.0-beta.2"))
        self.assertEqual(["1.0.0-rc.1", "latest"], release.docker_tags(["v1.0.0-beta.2"], "1.0.0-rc.1"))
        self.assertEqual(["1.0.0-beta.2"], release.docker_tags(["v1.0.0-beta.2", "v1.0.0-rc.1"], "v1.0.0-beta.2"))

    def test_other_betas_get_only_their_own_tag(self):
        self.assertEqual(["1.1.0-beta.1"], release.docker_tags(["v1.0.0"], "1.1.0-beta.1"))
        self.assertEqual(["0.25.0-beta.1"], release.docker_tags(["v0.24.0"], "0.25.0-beta.1"))

    def test_stable_release(self):
        tags = ["v0.24.0", "v1.0.0-rc.1"]
        self.assertEqual(["1.0.0", "1.0", "1", "latest"], release.docker_tags(tags, "1.0.0"))
        self.assertEqual(["1.0.1", "1.0", "1", "latest"], release.docker_tags([*tags, "v1.0.0"], "1.0.1"))

    def test_later_release_candidates_get_only_their_own_tag(self):
        self.assertEqual(["1.1.0-rc.1"], release.docker_tags(["v1.0.0"], "1.1.0-rc.1"))

    def test_zero_release_candidates_get_only_their_own_tag(self):
        self.assertEqual(["0.25.0-rc.1"], release.docker_tags(["v0.24.0"], "0.25.0-rc.1"))
        self.assertEqual(["0.24.0-rc.1"], release.docker_tags([], "0.24.0-rc.1"))

    def test_hotfix_to_an_older_line_keeps_only_its_minor_tag(self):
        self.assertEqual(["1.0.1", "1.0"], release.docker_tags(["v1.0.0", "v1.1.0"], "1.0.1"))
        self.assertEqual(["0.24.1", "0.24"], release.docker_tags(["v0.24.0", "v0.25.0"], "0.24.1"))

    def test_republishing_never_moves_latest_backwards(self):
        tags = ["v0.24.0", "v1.0.0-rc.1", "v1.0.0"]
        self.assertEqual(["1.0.0", "1.0", "1", "latest"], release.docker_tags(tags, "v1.0.0"))
        self.assertEqual(["0.24.0", "0.24"], release.docker_tags(["v0.24.0", "v1.0.0-rc.1"], "v0.24.0"))
        self.assertEqual(["1.0.0-rc.1"], release.docker_tags(tags, "v1.0.0-rc.1"))


class NextVersionTest(unittest.TestCase):
    def test_daily_and_weekly_bumps_follow_the_newest_release(self):
        tags = ["v0.24.0", "v0.24.1", "v0.25.0", "v0.25.2"]
        self.assertEqual("0.25.3", release.next_version(tags, "patch"))
        self.assertEqual("0.26.0", release.next_version(tags, "minor"))

    # The scheduled releases must never cut the first release, move past a beta
    # or release candidate, or go past 1.0 on their own.
    def test_refuses_without_a_release_or_after_a_prerelease(self):
        for tags in ([], ["v0.30.0", "v1.0.0-rc.1"], ["v1.0.0-rc.2", "v1.0.0"]):
            with self.assertRaises(release.NotScheduled):
                release.next_version(tags, "minor")


if __name__ == "__main__":
    unittest.main()

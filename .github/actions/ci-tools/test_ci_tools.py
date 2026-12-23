#!/usr/bin/env python3
"""The CI tools decide which checks run, so a mistake here skips one silently.

Each test guards a way that could happen: a diff read as harmless, a failed job
read as success, or a changed package left out of lint.
"""

import importlib.util
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
SCRIPTS = HERE.parents[2] / "scripts"
LINT = SCRIPTS / "lint-changed.sh"


def load(path):
    spec = importlib.util.spec_from_file_location(path.stem.replace("-", "_"), path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


jobs = load(HERE / "select-jobs.py")
case_collisions = load(SCRIPTS / "ci" / "case_collisions.py")


class Repo:
    def __init__(self, directory):
        self.root = Path(directory)
        self.git("init", "-qb", "main")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.invalid")

    def git(self, *args):
        return subprocess.run(["git", *args], cwd=self.root, check=True, stdout=subprocess.PIPE, text=True).stdout.strip()

    def write(self, **files):
        for name, text in files.items():
            path = self.root / name.replace("__", "/").replace("_go", ".go").replace("_mod", ".mod")
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)

    def commit(self):
        self.git("add", "-A")
        self.git("commit", "-qm", "change", "--allow-empty")
        return self.git("rev-parse", "HEAD")


class SelectionTests(unittest.TestCase):
    def test_paths_select_the_jobs_that_read_them(self):
        for path, go, web, darwin in (
            ("internal/catalog/repo.go", True, False, False),
            ("migrations/sql/1_a.sql", True, False, False),
            ("internal/nodeinstall/install.go", True, False, True),
            ("internal/procgroup/kill_darwin.go", True, False, True),
            ("web/src/pages/Home.tsx", False, True, False),
            ("web/src/api/v2/schema.ts", False, True, False),
            ("web/src/lib/scanCode.vectors.json", True, True, False),
            ("contracts/api/v2/openapi.json", True, True, False),
            (".github/workflows/ci.yml", True, True, False),
            ("go.mod", True, True, True),
            ("docs/architecture/email.md", False, False, False),
            ("docs/design/schemas/a.md", True, True, False),
            ("something/new.bin", True, True, True),
        ):
            with self.subTest(path):
                plan = jobs.classify([path])
                self.assertEqual((plan["go"], plan["web"], plan["darwin"]), (go, web, darwin))

    def test_a_diff_that_cannot_be_trusted_runs_everything(self):
        with tempfile.TemporaryDirectory() as directory:
            repo = Repo(directory)
            repo.write(README="a")
            base = repo.commit()
            repo.write(docs__a="b")
            (repo.root / "docs/a").rename(repo.root / "docs/a.md")
            head = repo.commit()
            event = {"pull_request": {"base": {"sha": base}, "head": {"sha": head}, "changed_files": 1}}
            previous = Path.cwd()
            os.chdir(repo.root)
            try:
                self.assertEqual((jobs.plan("pull_request", event)["go"], jobs.plan("push", event)["go"]), (False, True))
                event["pull_request"]["changed_files"] = 2
                self.assertTrue(jobs.plan("pull_request", event)["go"])
                event["pull_request"].update(changed_files=1, base={"sha": "0" * 40})
                self.assertTrue(jobs.plan("pull_request", event)["go"])
            finally:
                os.chdir(previous)


    def test_web_files_that_go_tests_read_exist(self):
        for path in jobs.GO_INPUTS_IN_WEB:
            self.assertTrue((HERE.parents[2] / path).is_file(), path)


class ResultTests(unittest.TestCase):
    def needs(self, go="true", **results):
        needs = {job: {"result": "success"} for job in (*jobs.ALWAYS_JOBS, *jobs.GO_JOBS, *jobs.WEB_JOBS)}
        needs["select"] = {"result": "success", "outputs": {"go": go, "web": "true"}}
        for job, result in results.items():
            needs[job.replace("_", "-")] = {"result": result}
        return needs

    def test_only_an_unselected_job_may_skip(self):
        self.assertEqual(jobs.check_results(self.needs()), [])
        self.assertEqual(jobs.check_results(self.needs(go="false", go_test="skipped")), [])
        for needs in (
            self.needs(go_test="skipped"),
            self.needs(go_test="failure"),
            self.needs(go="false", go_test="failure"),
            self.needs(web="cancelled"),
            self.needs(repo_checks="skipped"),
            self.needs(select="failure"),
        ):
            self.assertNotEqual(jobs.check_results(needs), [])

    def test_the_workflow_requires_every_job_it_runs(self):
        workflow = (HERE.parents[1] / "workflows" / "trusted-linux-ci.yml").read_text()
        required = workflow.split("name: CI result")[1].split("needs: [")[1].split("]")[0].split(", ")
        self.assertEqual(set(required), {"select", *jobs.ALWAYS_JOBS, *jobs.GO_JOBS, *jobs.WEB_JOBS})


class CaseCollisionTests(unittest.TestCase):
    def test_paths_that_name_one_file_on_macos_collide(self):
        for paths, collide in (
            (["src/Foo.ts", "src/foo.ts"], True),
            (["Src/a.ts", "src/b.ts"], True),
            (["src/Tabs.tsx", "src/tabs.ts"], True),
            (["src/Tabs/index.ts", "src/tabs.ts"], True),
            (["src/Foo/index.ts", "src/Foo/Index.js"], True),
            (["src/index.ts", "src/Index/index.ts"], True),
            (["src/App.tsx", "src/app.css"], False),
            (["src/foo.ts", "src/foo.tsx", "src/foo/index.ts"], False),
        ):
            with self.subTest(paths):
                self.assertEqual(bool(case_collisions.collisions(paths)), collide)


class LintTests(unittest.TestCase):
    def test_every_changed_package_is_linted_by_exactly_one_shard(self):
        with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as bin_dir:
            fake = Path(bin_dir) / "golangci-lint"
            fake.write_text('#!/bin/sh\nfor a; do case "$a" in ./*) echo "$a" ;; esac; done\n')
            fake.chmod(0o755)
            repo = Repo(directory)
            repo.write(go_mod="module example.com/m\n\ngo 1.27\n", old__a_go="package old\n",
                       gone__a_go="package gone\n", same__a_go="package same\n")
            base = repo.commit()
            repo.write(old__a_go="package old\n\nvar A = 1\n", internal__apiv2__a_go="package apiv2\n")
            (repo.root / "gone/a.go").unlink()
            repo.commit()
            repo.write(untracked__a_go="package untracked\n")

            def lint(shard, **env):
                return subprocess.run(
                    ["bash", str(LINT)], cwd=repo.root, check=True, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True,
                    env={**os.environ, "PATH": bin_dir + os.pathsep + os.environ["PATH"], "BASE_REF": base, "LINT_SHARD": shard, **env},
                ).stdout.split("\n")[:-1]

            changed = ["./internal/apiv2", "./old", "./untracked"]
            self.assertEqual(sorted(lint("all")), changed)
            shards = [[p for p in lint(f"{i}/2") if p.startswith("./")] for i in (1, 2)]
            self.assertEqual(sorted(shards[0] + shards[1]), changed)
            self.assertIn("./internal/apiv2", shards[0])
            self.assertIn("./same", lint("all", LINT_CHANGED_FULL_TREE="1"))
            self.assertEqual(repo.git("status", "--short"), "?? untracked/")


if __name__ == "__main__":
    unittest.main()

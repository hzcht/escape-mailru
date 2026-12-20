"""Tests for the Conventional Commits validator (stdlib unittest)."""

import importlib.util
import subprocess
import tempfile
import unittest
from pathlib import Path

MODULE_PATH = Path(__file__).with_name("check_commit_msg.py")
SPEC = importlib.util.spec_from_file_location("check_commit_msg", MODULE_PATH)
validator = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(validator)


class ValidateMessageTests(unittest.TestCase):
    def test_accepts_standard_messages(self):
        messages = [
            "feat: add thread cache",
            "fix(journal): repair a torn JSONL tail",
            "docs(scripts)!: drop legacy flags",
            "perf(exporter): stream downloads",
            "revert: feat: add thread cache",
            "feat: add feature\n\nExplain why the change is needed.",
            "Merge branch 'main' into feature",
        ]
        for message in messages:
            with self.subTest(message=message):
                self.assertEqual(validator.validate_message(message), [])

    def test_rejects_non_conventional_messages(self):
        bad = {
            "Large fix. For user auth": "header must be",
            "Docs  fixes": "header must be",
            "added new files": "header must be",
            "Feat: capitalised type": "header must be",
            "feature: unknown type": "unknown type",
            "fix(BAD): uppercase scope": "header must be",
            "fix: missing period.": "must not end with a period",
            "fix:no space": "header must be",
            "": "is empty",
        }
        for message, expected in bad.items():
            with self.subTest(message=message):
                errors = validator.validate_message(message)
                self.assertTrue(errors, message)
                self.assertTrue(
                    any(expected in error for error in errors),
                    f"{message!r}: {errors}",
                )

    def test_unknown_type_and_header_length(self):
        errors = validator.validate_message("deps: add module")
        self.assertTrue(any("unknown type" in e for e in errors), errors)

        long_header = "feat: " + "x" * 100
        errors = validator.validate_message(long_header)
        self.assertTrue(any("maximum" in e for e in errors), errors)

    def test_body_requires_blank_line(self):
        errors = validator.validate_message("feat: add thing\nbody without blank line")
        self.assertTrue(any("blank line" in e for e in errors), errors)

    def test_strips_comments_and_scissors(self):
        message = (
            "feat(capture): watch every tab\n"
            "\n"
            "Body text.\n"
            "\n"
            "# Please enter the commit message for your changes.\n"
            "# ------------------------ >8 ------------------------\n"
            "ignored diff line\n"
        )
        self.assertEqual(validator.validate_message(message), [])

    def test_fixup_only_when_allowed(self):
        message = "fixup! feat: add thing"
        self.assertTrue(validator.validate_message(message))
        self.assertEqual(validator.validate_message(message, allow_fixup=True), [])


class NormalizeRangeTests(unittest.TestCase):
    def test_zero_shas(self):
        zero = "0" * 40
        self.assertEqual(validator.normalize_range(f"{zero}..abc123"), "abc123")
        self.assertIsNone(validator.normalize_range(f"abc123..{zero}"))
        self.assertEqual(validator.normalize_range("a1b2c3..d4e5f6"), "a1b2c3..d4e5f6")
        self.assertEqual(validator.normalize_range("HEAD~1..HEAD"), "HEAD~1..HEAD")


class GitRangeTests(unittest.TestCase):
    def _git(self, repo, *args):
        subprocess.run(
            ["git", *args],
            cwd=repo,
            check=True,
            capture_output=True,
        )

    def _commit(self, repo, message):
        self._git(repo, "add", "file.txt")
        subprocess.run(
            [
                "git",
                "-c",
                "user.name=Test",
                "-c",
                "user.email=test@example.com",
                "commit",
                "-q",
                "-m",
                message,
            ],
            cwd=repo,
            check=True,
            capture_output=True,
        )

    def test_range_reports_only_invalid_commits(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            self._git(repo, "init", "-q")
            (repo / "file.txt").write_text("one", encoding="utf-8")
            self._commit(repo, "feat: first commit")
            (repo / "file.txt").write_text("two", encoding="utf-8")
            self._commit(repo, "Bad message without type")
            (repo / "file.txt").write_text("three", encoding="utf-8")
            self._commit(repo, "fix(exporter): third commit")

            checked, failures = validator.validate_range("HEAD~2..HEAD", cwd=tmp)
            self.assertEqual(checked, 2)
            self.assertEqual(len(failures), 1)
            self.assertIn("Bad message without type", failures[0][1])
            self.assertTrue(failures[0][0])

            checked, failures = validator.validate_range("HEAD~1..HEAD", cwd=tmp)
            self.assertEqual(checked, 1)
            self.assertEqual(failures, [])


if __name__ == "__main__":
    unittest.main()

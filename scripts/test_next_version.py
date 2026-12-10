import unittest

from next_version import next_tag


class NextVersionTest(unittest.TestCase):
    def test_largest_bump_from_squash_commits(self):
        cases = [
            (["fix: correct output", "perf(cli): reduce startup time"], "v1.9.4"),
            (["feat(rpc): add an action", "fix: correct output"], "v1.10.0"),
            (["feat: add an action", "refactor(cli)!: remove a flag"], "v2.0.0"),
            (["fix: change output\n\nBREAKING CHANGE: parse JSON instead"], "v2.0.0"),
            (["fix: change output\n\nBREAKING-CHANGE: parse JSON instead"], "v2.0.0"),
            (["docs: add example\n\nfeat: an example commit", "ci: run checks"], None),
            ([], None),
        ]
        for messages, expected in cases:
            with self.subTest(messages=messages):
                self.assertEqual(next_tag("v1.9.3", messages), expected)

    def test_breaking_change_before_one(self):
        self.assertEqual(next_tag("v0.9.3", ["feat!: replace API"]), "v0.10.0")

    def test_beta_is_not_a_stable_baseline(self):
        with self.assertRaises(ValueError):
            next_tag("v1.9.3-beta.2", ["fix: correct output"])


if __name__ == "__main__":
    unittest.main()

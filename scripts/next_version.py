"""Print the next stable tag for HEAD, or nothing if no commit warrants a release."""

import re
import subprocess
import sys


NUMBER = r"(0|[1-9][0-9]*)"
HEADER = re.compile(r"(?P<type>[a-z]+)(?:\([^()\n]+\))?(?P<breaking>!)?: \S")
BREAKING_NOTE = re.compile(r"^BREAKING[ -]CHANGE: \S", re.MULTILINE)


def next_tag(previous, messages):
    match = re.fullmatch(rf"v{NUMBER}\.{NUMBER}\.{NUMBER}", previous)
    if not match:
        raise ValueError(f"Expected a stable vX.Y.Z release tag, got {previous!r}")
    major, minor, patch = map(int, match.groups())
    bump_minor = False
    bump_patch = False
    for message in messages:
        subject, _, body = message.partition("\n")
        header = HEADER.match(subject)
        if not header:
            continue
        if header["breaking"] or BREAKING_NOTE.search(body):
            return f"v{major + 1}.0.0" if major else f"v0.{minor + 1}.0"
        if header["type"] == "feat":
            bump_minor = True
        elif header["type"] in ("fix", "perf"):
            bump_patch = True
    if bump_minor:
        return f"v{major}.{minor + 1}.0"
    if bump_patch:
        return f"v{major}.{minor}.{patch + 1}"
    return None


def main(previous):
    # A rerun can target a main commit older than the current published release.
    if subprocess.run(["git", "merge-base", "--is-ancestor", previous, "HEAD"]).returncode:
        sys.exit(f"Cannot resolve a version: {previous} is not an ancestor of this checkout.")
    messages = subprocess.check_output(
        ["git", "log", "--first-parent", "-z", "--format=%B", f"{previous}..HEAD"],
        encoding="utf-8", errors="replace",
    )
    tag = next_tag(previous, messages.split("\0"))
    if tag:
        print(tag)


if __name__ == "__main__":
    main(sys.argv[1])

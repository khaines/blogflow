#!/usr/bin/env python3
"""Check .trivyignore.yaml, the file the image scan reads. Run from the repository root.
An entry without expired_at never expires, and a YAML reader could disagree with Trivy, so this allows one fixed form.
"""

from datetime import date, timedelta
from pathlib import Path
import re, sys

FILE = Path(".trivyignore.yaml")
ENTRY = (r"  - id: (?:CVE-\d{4}-\d{4,}|GHSA(?:-[0-9a-z]{4}){3})\n"
         r'    statement: "[^"\\\s][^"\\\n]*"\n'
         r"    expired_at: (\d{4}-\d\d-\d\d)\n")
# A comment may only stand above the key: between entries, another reader could end the line earlier.
FORM = re.compile(r"(?:#[^\n]*\n)*(?:vulnerabilities: \[\]\n|vulnerabilities:\n(?:" + ENTRY + ")+)")


def validate(data: bytes) -> list[str]:
    # YAML also ends a line at CR, NEL and U+2028, which could hide an entry in a comment.
    if bad := re.search(rb"[^\n\x20-\x7e]", data):
        return [f"line {data[:bad.start()].count(10) + 1}: use printable ASCII and LF line ends only"]
    if not FORM.fullmatch(body := data.decode("ascii")):
        return ["the file must have exactly the form that its own comment shows"]
    # Trivy reads 0001-01-01 as "no date", which never expires: hence a lower limit as well.
    def in_range(day: str) -> bool:
        try:
            return date(2000, 1, 1) <= date.fromisoformat(day) <= date.today() + timedelta(days=90)
        except ValueError:  # an impossible date, such as 2027-02-30
            return False
    return [f"expired_at {day} is not a real date, or it is more than 90 days ahead"
            for day in re.findall(ENTRY, body) if not in_range(day)]


def main() -> int:
    errors: list[str] = []
    if FILE.is_symlink():
        errors.append("it is a symbolic link, so the check and the scan could read different files")
    elif FILE.is_file():
        errors += validate(FILE.read_bytes())
    else:
        errors.append("the file is missing")
    for error in errors:
        print(f"::error file={FILE}::{error}")
    if not errors:
        print(f"{FILE}: ok")
    return 1 if errors else 0

sys.exit(main())

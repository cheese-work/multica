#!/usr/bin/env python3
"""Require GitHub's explicit bash shell (which enables pipefail) for tee pipelines."""
import re
import sys
from pathlib import Path


def violations(workflow):
    # CI steps start with an indented '- name:' or '- uses:'. Treat every tee
    # pipeline as needing protection, including future test and lint commands.
    steps = re.split(r'(?m)^(?=\s*- (?:name|uses):)', workflow)
    errors = []
    for step in steps:
        if not re.search(r'\|&?\s*(?:\\\s*\n\s*)?tee\b', step):
            continue
        if (not re.search(r'(?m)^\s*shell:\s*bash\s*$', step)
                or re.search(r'\bset\s+\+\w*o\s+(?:pipefail|errexit)\b', step)
                or re.search(r'\bset\s+\+[a-zA-Z]*e[a-zA-Z]*(?:\s|$)', step)
                or re.search(r'\|&?\s*(?:\\\s*\n\s*)?tee\b[^\n]*\|\|', step)):
            errors.append(step.strip().splitlines()[0])
    return errors


if __name__ == '__main__':
    path = Path(sys.argv[1] if len(sys.argv) > 1 else '.github/workflows/ci.yml')
    failures = violations(path.read_text())
    if failures:
        print('Unsafe tee pipelines: ' + ', '.join(failures), file=sys.stderr)
        sys.exit(1)
    print(f'{path}: tee pipelines use explicit bash with pipefail')

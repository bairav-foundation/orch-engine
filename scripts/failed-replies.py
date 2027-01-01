#!/usr/bin/env python3
"""Print the replies that failed a check, from `bairav eval run --json` reports.

  python3 scripts/failed-replies.py report.json [...]
"""
import json
import sys

for path in sys.argv[1:]:
    try:
        data = json.load(open(path))
    except (OSError, ValueError) as err:
        print(f"{path}: {err}")
        continue
    for suite in data if isinstance(data, list) else [data]:
        for case in suite["cases"]:
            seen = set()
            for attempt in case["attempts"]:
                reply = attempt["reply"].strip()
                if not attempt.get("failures") or reply in seen:
                    continue
                seen.add(reply)
                print(f"\n{path.rsplit('/', 1)[-1]}  {suite['suite']}/{case['name']}  {'; '.join(attempt['failures'])}")
                print("  | " + reply.replace("\n", "\n  | "))

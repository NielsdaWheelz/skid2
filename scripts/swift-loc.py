import re
from collections import Counter
from pathlib import Path


string_start = re.compile(r'(#*)("""$|")')


def swift_loc(source):
    """Count nonblank lines with code, preserving literals and skipping comments."""
    lines = 0
    block_depth = 0
    # A string ends with its quote(s) and hashes. An interpolation ends with ')'.
    ends = []
    for line in source.splitlines():
        has_code = False
        i = 0
        while i < len(line):
            if block_depth:
                if line.startswith("/*", i):
                    block_depth += 1
                    i += 2
                elif line.startswith("*/", i):
                    block_depth -= 1
                    i += 2
                else:
                    i += 1
            elif ends and ends[-1] != ")":
                end = ends[-1]
                escape = "\\" + end.lstrip('"')
                has_code |= not line[i].isspace()
                if line.startswith(end, i):
                    ends.pop()
                    i += len(end)
                elif line.startswith(escape, i):
                    i += len(escape)
                    if line.startswith("(", i):
                        ends.append(")")
                    i += 1
                else:
                    i += 1
            elif line.startswith("//", i):
                break
            elif line.startswith("/*", i):
                block_depth = 1
                i += 2
            elif match := string_start.match(line, i):
                hashes, quotes = match.groups()
                ends.append(quotes + hashes)
                has_code = True
                i = match.end()
            else:
                if ends and line[i] == "(":
                    ends.append(")")
                elif ends and line[i] == ")":
                    ends.pop()
                has_code |= not line[i].isspace()
                i += 1
        lines += has_code
    return lines


root = Path(__file__).resolve().parent.parent / "macos/Sources"
targets = Counter()
for path in root.rglob("*.swift"):
    if not path.is_file():
        continue
    parts = path.relative_to(root).parts
    if "Gen" not in parts and ".build" not in parts:
        targets[parts[0]] += swift_loc(path.read_text(encoding="utf-8"))
for target, lines in sorted(targets.items()):
    print(f"{target}: {lines}")
total = sum(targets.values())
limit = 2500
print(f"production swift loc: {total} / {limit}")
raise SystemExit(total > limit)

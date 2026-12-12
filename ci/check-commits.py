"""Check the commits introduced by a pull request, excluding merge commits."""
import re
import subprocess
import sys


def git(*args, data=None):
    return subprocess.check_output(["git", *args], input=data, text=True).strip()


base, head = sys.argv[1:]
commits = git("rev-list", "--no-merges", f"{base}..{head}").splitlines()
errors = []
for sha in commits:
    author, message = git("show", "-s", "--format=%an <%ae>%x00%B", sha).split("\0", 1)
    trailers = git("interpret-trailers", "--parse", data=message).splitlines()
    lines = message.splitlines()
    if not re.fullmatch(r"[a-z]+\([\w./-]+\)!?: \S.*", lines[0]) or len(lines[0]) > 72:
        errors.append(f"{sha}: expected type(scope): subject within 72 characters")
    body = "\n".join(lines[2:len(lines) - len(trailers)]).strip()
    if len(lines) < 3 or lines[1] or not body:
        errors.append(f"{sha}: include a short body after a blank line")
    if len(body) >= 100:
        print(f"::warning::{sha}: consider shortening the body to under 100 characters")
    if f"Signed-off-by: {author}" not in trailers:
        errors.append(f"{sha}: sign off using the commit author's name and email")

if errors:
    sys.exit("\n".join(errors))
print(f"Checked {len(commits)} commits")

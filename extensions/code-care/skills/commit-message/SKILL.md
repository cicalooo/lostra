---
name: commit-message
description: Write a git commit message for the current changes. Use when the user asks to commit or for a commit message.
---
# Commit message

1. Read what will be committed: `git diff --staged`, or `git diff` if nothing is staged.
2. Read `git log -n 10 --oneline` and follow the style of this repository.
3. Write the first line in the imperative, at most 72 characters, without a full stop. It says what the commit does.
4. Add a body only if the reason is not obvious. Explain why, not what the diff already shows.
5. If the changes do unrelated things, suggest separate commits.

Show the message first. Commit only if the user asked for that, and never push by yourself.

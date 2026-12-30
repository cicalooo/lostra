---
name: code-review
description: Review a code change for real problems. Use when the user asks for a review of a diff, a commit, a branch or a file.
---
# Code review

1. Find out what changed: `git diff`, `git diff --staged` or `git show COMMIT`. Read the message or the request to learn what the change is meant to do.
2. Read the code around each change, and search for the callers of every function whose behaviour changed. A diff alone hides most bugs.
3. Look for, in this order:
   - wrong results: conditions, edge cases, empty input, errors that are ignored
   - lost or leaked data, missing checks on input from outside
   - callers and tests that the change breaks or forgets
   - code that is not needed
4. Check each suspicion against the code before you report it. Leave out what you cannot support.

Report the findings with the worst first. For each one give the file and line, what goes wrong and when, and the smallest fix.
Leave matters of taste out unless the user asks for them. If you found nothing, say so and say what you did not check.
Do not change any files during a review.

---
name: find-the-bug
description: Find the cause of a bug before fixing it. Use when something fails, crashes or gives a wrong result and the reason is not known yet.
---
# Find the bug

1. Reproduce it. Run the failing command or test and read the whole error. If you cannot reproduce it, ask for the exact steps and output.
2. Write down one guess about the cause, and what you would see if it were true.
3. Test that guess with the cheapest check: read the code, print a value, run a smaller case. Change one thing at a time.
4. If the guess was wrong, undo the experiment and make a new guess from what you learned. After three wrong guesses, stop and tell the user what you know.
5. Fix the cause, not the place where it shows. Search for other callers with the same problem.
6. Run the failing case again, then the other tests.

Tell the user the cause in one or two sentences, what you changed, and how you checked it.

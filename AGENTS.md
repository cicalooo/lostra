# AGENTS.md — Lostra

## Feature delivery workflow

- After implementing any new feature in Lostra:
  1. Verify with `cargo test -q` and `cargo clippy --all-targets -- -D warnings`.
  2. Commit the changes (no AI co-author or "Generated with ..." trailers) and push to `origin/main`.
  3. Rebuild the Arch package in a temporary directory from `packaging/aur/lostra/PKGBUILD` with `LOSTRA_SRC="git+file:///home/user/Projects/lostra#branch=main"` and `PKGDEST="$TMP/out" makepkg -f`.
  4. Install only the main package (exclude `lostra-debug`): `sudo pacman -U --noconfirm "$TMP/out"/lostra-[0-9]*.pkg.tar.zst`.
  5. Reload systemd user units (`systemctl --user daemon-reload`) and restart `lostrad.service` if it is active (`systemctl --user is-active --quiet lostrad.service && systemctl --user restart lostrad.service`).
- When multiple small features or fixes are completed together, batch them into one commit, push, rebuild, and install instead of running the cycle for each one.
- Documentation- or rule-only changes do not require a package rebuild or reinstall.

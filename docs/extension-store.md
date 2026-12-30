# Plan: extensions and the extension store

Status: plan only, nothing here is built.

## The idea in short

An extension is a folder with a manifest. It bundles things Lostra already understands: skills, personalities, prompt templates, themes, and at most one MCP server for tools.
The store is a list of such folders in a public Git repository. Lostra downloads the list, shows it, and installs what you pick.

There is no plugin API inside Lostra. Third-party code never runs in `lostra` or `lostrad`, because `lostrad` holds the keys to every chat. Rust also has no stable plugin interface, so compiled plugins would break with each release. An MCP server is a separate process, can be written in any language, and Lostra already has permissions, approval cards and timeouts for its tools.

## What an extension looks like

```
pdf-forms/
  extension.toml
  skills/fill-form/SKILL.md
  personalities/clerk.toml
  prompts/summary.md
  themes/paper-blue.toml
  server.py
```

```toml
id = "pdf-forms"               # letters, digits, dashes; folder name and prefix of its tools: pdf-forms__fill
name = "PDF forms"
version = "1.2.0"
about = "Reads and fills in PDF forms."
license = "MIT"
lostra = "2.2"                 # oldest Lostra it works with

[server]                       # leave out when there are no tools
command = "python3"            # a system program, or a path inside the folder
args = ["server.py"]
needs = ["python-pypdf"]       # Arch packages; Lostra shows the command and does not run it

[access]                       # everything is off unless it is listed, and you see it before you install
network = ["api.example.org"]  # shown to you; the sandbox can only switch the network on or off
folders = "read"               # none, read or write, for folders you pick
```

Everything else is found by folder, so a bundle of skills needs only the first five lines.

## Safety

This is the main work, because a store means running strangers' code.

1. **MCP servers have no sandbox today.** They run as you, with your environment. One of them could connect to `lostrad.sock` and read every chat while the store is unlocked. That is acceptable for a server you configured yourself, but not for one from a store.
2. **Extension servers run in `bubblewrap`**, like the shell tool. They see the system and their own folder read-only, plus a private data folder. They do not see your home folder, the runtime folder with the socket, or your environment variables. Network and folders are added only if the manifest asks and you agree.
3. **Folders are fixed when the server starts.** One server serves all chats, so it cannot follow the folders of one chat. You pick its folders when you install it.
4. **Tools ask first.** Permission starts at `ask`. The manifest cannot change that; you can, in `/settings`.
5. **Downloads are pinned.** The list names an exact archive and its SHA-256. Unpacking refuses links, absolute paths and `..`.
6. **Updates never install themselves.** `/extensions` shows that there is one. If it asks for more access, that is marked and you confirm it again.
7. **Bad versions can be withdrawn.** The list has a `revoked` section; a revoked version is switched off with a notice the next time the list is loaded.
8. **Lostra goes online only when you open the store.** No background checks and no statistics.

Not solved by any of this: a skill or a tool result is text the model reads, so a malicious one can try to steer it. Review of the list, the `ask` permission and the sandbox limit the damage.

## The store

A public repository, for example `cicalooo/lostra-extensions`, with one file per extension:

```toml
# extensions/pdf-forms.toml
id = "pdf-forms"
source = "https://github.com/someone/pdf-forms"
[[version]]
number = "1.2.0"
archive = "https://github.com/someone/pdf-forms/archive/<commit>.tar.gz"
sha256 = "..."
```

- Authors add or update an extension with a pull request. CI checks the manifest, the hash and the unpacked size. A person reads the changes and merges.
- CI joins the files into one `index.json`, which Lostra fetches over HTTPS.
- This costs nothing to host and has a public history. You can point `[extensions] index` at another list, or at a local file.

Rejected: the AUR, because it installs as root and nobody checks the access, and a server of our own, because it needs accounts, hosting and moderation before there are any extensions.

## How it feels to use

- `/extensions` opens a list like the other pickers: installed ones first, then the store, with search.
- `Enter` shows a card: what it adds, what it may access, where it comes from, its version. `y` installs, `n` goes back.
- `x` removes it, `Space` switches it on or off.
- `lostra ext add <folder>`, `lostra ext list`, `lostra ext remove <id>` do the same in the shell. `add` with a local folder is also how authors test.

## Where it goes in the code

| Part | Place |
| --- | --- |
| Manifest, find, install, remove | new `src/extensions.rs` |
| Installed files | `~/.local/share/lostra/extensions/ID/`, settings in `[extensions.ID]` of `config.toml` |
| Skills | one more folder in `skills::find` |
| Personalities, templates, themes | one more folder in `Config::names_in`, `Config::prompt_presets`, `theme::names` |
| Tools | merged in where REA is today, `rea::effective_mcp` |
| Sandbox | split the base out of `tools::bwrap` and use it in `mcp::Server::start` |

Your own files win when a name is taken twice, as they already do for skills.

## Order of work

1. **Local bundles without code.** Manifest, `lostra ext add/list/remove`, skills, personalities, templates and themes from a bundle. Useful by itself for sharing setups.
2. **Tools.** Sandboxed MCP servers, the access card, the folder choice. Test: a hostile fake server that tries the socket, the home folder and the network.
3. **The store.** The repository with its CI, the index, download and hash check, `/extensions`, updates and withdrawal.
4. **Only if people ask for it:** MCP prompts as slash commands, a signed index, hooks before and after a reply.

The store can open after step 1 if it takes only bundles without a server. Servers have to wait for step 2.

## For you to decide

1. **Who reviews pull requests?** The plan assumes you. If not, the store should offer only bundles without a server.
2. **Tools at the start, or later?** Recommended: later. Bundles alone are safer and much less work, and they show whether people want a store at all.
3. **Extensions that need your real desktop,** such as a browser or the clipboard, do not fit the sandbox. Recommended: leave them out. They can still be set up by hand under `[mcp.NAME]`.

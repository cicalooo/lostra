# Extensions and the store

An extension is a folder that bundles skills, personalities, prompt templates and themes. It is only text: nothing in it is started by Lostra.
The store is the [`extensions/`](../extensions) folder of this repository, with a list in `extensions/index.toml`.

## Using it

- `/extensions` lists what is installed and what the store has. `Enter` opens one: install, update or remove it, or read its files first.
- `lostra ext list`, `lostra ext add <id>`, `lostra ext remove <id>` do the same in the shell. `add` again updates.

Lostra asks the store only when you open it. It never updates an extension by itself.

Installing copies the files into `~/.config/lostra/`, where you can edit them like your own. A receipt in `extensions/ID.toml` remembers them.
A file you already have is never overwritten: the install stops and names it. Files you changed stay when you update or remove an extension. `/verbosity` changes a personality's file too.

## Writing one

```
my-extension/
  extension.toml
  skills/NAME/SKILL.md        and other text files the skill needs
  personalities/NAME.toml
  prompts/NAME.md
  themes/NAME.toml
```

```toml
id = "my-extension"           # the folder's name: letters, digits, dots, dashes
name = "My extension"
version = "1.0.0"
about = "One short line for the list."
author = "you"
license = "MIT"
```

Try it with `lostra ext add ./my-extension`. Up to 100 text files of 256 KiB each are allowed, no links and no other folders.

To publish it, put the folder into `extensions/`, update the list, and commit both:

```sh
cargo run -q --bin lostra -- ext pack extensions/*/ > /tmp/index.toml && mv /tmp/index.toml extensions/index.toml
```

`cargo test` fails while the list does not match the folders. Others can publish with a pull request, so a review is reading the diff.
After a push, GitHub can serve the old list for about five minutes.

For a list of your own, set `[extensions] index` to another `https://` address or a file. The extension folders have to lie beside it.

## Safety

- Files are accepted only in the four folders above. Settings, profiles, `RULES.md` and MCP servers are out of reach.
- Every file must match the SHA-256 in the list. That catches damaged or mixed-up downloads. It does not protect against someone who can change this repository.
- Skills and personalities are text the model follows, so a bad one can still try to steer it. Read it before you install it, and keep `shell` and the write tools on `ask`.

## Later: extensions with tools

Left out on purpose. A tool would come as an MCP server, which is a program from a stranger. MCP servers run as you, without a sandbox, and one could connect to `lostrad.sock` and read every chat while the store is unlocked. Before the store accepts servers, it needs:

1. **A sandbox.** The server runs in `bubblewrap`, like the shell tool: the system and its own folder read-only, a private data folder, and no home folder, runtime folder or environment variables. Split the base out of `tools::bwrap` and use it in `mcp::Server::start`.
2. **Access you agree to.** The manifest asks for network or folders, the card shows it, and an update that asks for more has to be confirmed again. One server serves all chats, so you pick its folders when you install it.
3. **Permission `ask`** for its tools, which the manifest cannot change.
4. **A way to withdraw a bad version**, and a test with a hostile server that tries the socket, the home folder and the network.

Servers that need the real desktop, such as a browser, do not fit this. They can be set up by hand under `[mcp.NAME]`.

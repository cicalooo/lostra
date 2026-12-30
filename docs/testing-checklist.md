# Testing checklist

What the automated tests could not check, because it needs the GPU, a real model, a real desktop or your eyes.
Each item says what should happen. `nvidia-smi` in a second terminal shows the VRAM.

## Start here

- [ ] `lostra --version` prints 2.1.1, and `lostra doctor` has no red lines.
- [ ] `lostra` opens, accepts your passphrase and shows your earlier chats, if there are any.

## The model and memory

- [ ] The first message loads Qwen4. The box's top edge glows while it loads, fills while it reads, then moves.
- [ ] `Ctrl+C` closes Lostra, and VRAM and RAM are back to normal within about 5 seconds.
- [ ] The same when you close the terminal window, also in the middle of a reply and while the model is still loading.
- [ ] With two windows open, closing one keeps the model. Closing the second unloads it.
- [ ] `Ctrl+Q` during a long reply: the model stays, and the whole reply is there when you open Lostra again.
- [ ] `Esc` stops a reply right away: while it thinks, while it writes, while a tool runs and while the model loads.
- [ ] Changing the temperature does not reload the model. Changing the context does.

## Look and motion

- [ ] Thinking streams in a window of up to 16 lines (half of a small window) with a soft top edge, and folds up when the answer starts.
- [ ] The motion feels right and does not flicker in your terminal. `[ui] reduced_motion = true` turns it off.
- [ ] Your messages, the thinking and tool cards, and the answers are easy to tell apart at a glance, also over a wallpaper.
- [ ] Click a thinking line or a tool call: it opens and closes. `t` while reading opens all thinking.
- [ ] Colors are readable in your theme, also the dashed frame of plan mode and the thick red one of yeet mode.
- [ ] It still looks right in a small window and while you resize it during a reply.

## Copy and paste

- [ ] Drag over part of an answer, let go, and paste it into another program. Wrapped lines come out as one line.
- [ ] Drag past the top or bottom edge: the chat scrolls along.
- [ ] Double-click takes a word or path, triple-click the whole line.
- [ ] `Ctrl+Shift+C` copies the selection. If your terminal sends it as `Ctrl+C`, it must copy and not close Lostra.
- [ ] `Ctrl+V` and `Ctrl+Shift+V` both paste text. `Ctrl+V` with an image in the clipboard attaches the image.

## Commands

- [ ] Type `/`, then a few letters: the list narrows and the explanation follows the marked line.
- [ ] `Tab` completes, `Enter` runs, `Esc` closes the list. `/attach ~/` and `/cd ~/` complete paths.

## Modes

- [ ] Plan: ask for a change in a real project. The model explores, changes nothing and ends with a plan. `/go` starts it.
- [ ] Default: ask about a file outside the open folders. The card names the folder; `a` opens it for this chat only.
- [ ] Start `lostra` inside a project: "what is in this folder?" works without any settings.
- [ ] `lostra yeet` in a test folder: the model works through a task without asking and can use your own tools (cargo, git).
- [ ] Switch to yeet with `Shift+Tab` or `/yeet` while a question is open: that question still waits for you.

## Skills and personalities

- [ ] `/personality new NAME`, describe someone, `Ctrl+S`: the next reply is in character. `/verbosity low` and `high` make a clear difference.
- [ ] In character, ask for a change to a file: the file, the commands and the approval card stay plain.
- [ ] `/personality default`, then `Ctrl+N`: the new chat answers in character. `/personality off` answers plainly.
- [ ] Ask for something one of your skills covers, without naming it: the model loads it with the `skill` tool first.
- [ ] `/skill NAME do something`: the skill shows as a folded section above your message.

- [ ] `/extensions`: install Companions, pick one of its personalities, then remove the extension again.

## Profile editor (Ctrl+P)

- [ ] Press `n`, pick "From a model file…", choose a model file, and confirm the profile shows "ready" and becomes the default.
- [ ] Change a sampling value with the arrow keys, then `Backspace`: it goes back to the default.
- [ ] Edit the system prompt, save with `Ctrl+S`, and ask the model something that shows it follows the new prompt.
- [ ] Point "Prompt file" at a markdown file, change that file in another editor, and the next reply follows it.
- [ ] `Ctrl+E` in the prompt opens your editor (`$EDITOR`, or vim if it is not set) and brings the text back.

## Basalt

Only its scripted mode was tested: starting, the key, streaming and unloading. The options for a real model were not.

- [ ] `Ctrl+P`, `n`, "New basalt", give it a name, then `Enter` on Model file and pick your pack.
- [ ] `l` shows the command. Compare it with the config that came with your pack.
- [ ] `u`, then send a message. The model loads, thinks, answers and calls a tool.
- [ ] Attach an image (vision is on in a new Basalt profile).
- [ ] `Ctrl+C` frees the VRAM. `pgrep -f serve.server` prints nothing afterwards.
- [ ] `lostra bench -p NAME` fills in the measured speed, which `l` then shows.

## Everything else

- [ ] Attach a PDF and a short video and ask about them.
- [ ] Ask something that needs the web: search results, then a page read through Firecrawl.
- [ ] `lostra keyring`, log out and in again: Lostra opens without asking for the passphrase.
- [ ] A long chat compacts by itself, and `/summary` shows what was kept.
- [ ] Leave a question open until the auto-lock (30 minutes): after unlocking, the same chat comes back.
- [ ] `/export ~/chat.age`, then `/import` it again.

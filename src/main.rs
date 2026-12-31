use anyhow::{Context, Result, bail};
use clap::{Parser, Subcommand};
use lostra::client::Client;
use lostra::config::{Config, DEFAULT_CONFIG, Mode, Paths, Scope};
use lostra::proto::Event;
use lostra::store::{Message, Part, Session};
use lostra::{extensions, setup, tui};
use serde_json::json;
use std::io::{IsTerminal, Read, Write};
use std::path::PathBuf;

/// Encrypted terminal chat for local LLMs. Without a command it opens the chat.
#[derive(Parser)]
#[command(version)]
struct Cli {
    /// Model profile for a new chat
    #[arg(short, long, global = true)]
    profile: Option<String>,
    #[command(subcommand)]
    command: Option<Cmd>,
}

#[derive(Subcommand)]
enum Cmd {
    /// Open the chat with full access: no sandbox, no folder limits, no questions
    Yeet,
    /// Open the chat in plan mode: it looks at everything and changes nothing
    Plan,
    /// First run: configure model folders and create the vault
    Setup {
        /// Folder that already holds the model files
        #[arg(long)]
        models: Option<PathBuf>,
        /// Write the settings and stop
        #[arg(long)]
        config_only: bool,
    },
    /// Ask one question and print the answer. Reads stdin too.
    Ask {
        prompt: Vec<String>,
        /// Continue the most recent chat
        #[arg(short, long)]
        r#continue: bool,
        /// high, low or off
        #[arg(long)]
        think: Option<String>,
        /// Attach a file
        #[arg(short, long)]
        file: Vec<PathBuf>,
    },
    /// Manage model files: list, pull, verify or rm
    Models {
        #[arg(default_value = "list")]
        action: String,
        /// Profile name, default all for list
        name: Option<String>,
    },
    /// Manage extensions: list, add, remove or pack
    Ext {
        #[arg(default_value = "list")]
        action: String,
        /// Ids from the store, or folders with an extension.toml
        names: Vec<String>,
    },
    /// Check the machine, engines, tools and services
    Doctor,
    /// Time the engine at full context and save the result in the profile
    Bench {
        /// Prompt size; the default fills the window
        #[arg(long)]
        tokens: Option<u64>,
    },
    /// List chats with their ids
    Sessions,
    /// Export a chat. Encrypted with age unless --plain is given.
    Export {
        session: String,
        path: PathBuf,
        /// Write readable markdown (or JSON for a .json path)
        #[arg(long)]
        plain: bool,
        /// Only the active branch
        #[arg(long)]
        branch: bool,
    },
    /// Import an exported chat
    Import { path: PathBuf },
    /// check or show the settings
    Config {
        #[arg(default_value = "show")]
        action: String,
    },
    /// Change the passphrase
    Passwd,
    /// Unlock through the desktop keyring from now on
    Keyring,
    /// Wipe chat history, attachments, and vault to start fresh (keeps default profile by default)
    Reset {
        /// Keep all model profiles instead of only the active default profile
        #[arg(long)]
        keep_all_profiles: bool,
        /// Do not ask for confirmation
        #[arg(short, long)]
        yes: bool,
    },
    /// Forget the keys until the next unlock
    Lock,
    /// Stop the engine and free its memory
    Stop,
}

#[tokio::main]
async fn main() {
    if let Err(e) = run().await {
        eprintln!("lostra: {e:#}");
        std::process::exit(1);
    }
}

async fn open(paths: &Paths) -> Result<(Client, tokio::sync::mpsc::UnboundedReceiver<Event>)> {
    let (client, events) = Client::connect(paths).await?;
    setup::unlock(&client).await?;
    Ok((client, events))
}

async fn run() -> Result<()> {
    let cli = Cli::parse();
    let paths = Paths::from_env()?;
    let mode = match cli.command {
        None => Some(Mode::Default),
        Some(Cmd::Plan) => Some(Mode::Plan),
        Some(Cmd::Yeet) => Some(Mode::Yeet),
        _ => None,
    };
    if let Some(mode) = mode {
        if !std::io::stdout().is_terminal() {
            bail!("the chat needs a terminal; use `lostra ask` in scripts");
        }
        let (client, events) = Client::connect(&paths).await?;
        return tui::run(paths, client, events, cli.profile, mode).await;
    }
    let Some(command) = cli.command else { return Ok(()) };
    match command {
        Cmd::Yeet | Cmd::Plan => {}
        Cmd::Setup { models, config_only } => setup::setup(&paths, models, config_only).await?,
        Cmd::Ask { prompt, r#continue, think, file } => ask(&paths, cli.profile, prompt.join(" "), r#continue, think, file).await?,
        Cmd::Models { action, name } => models(&paths, &action, name.or(cli.profile)).await?,
        Cmd::Ext { action, names } => ext(&paths, &action, &names).await?,
        Cmd::Doctor => {
            if !setup::doctor(&paths).await? {
                std::process::exit(1);
            }
        }
        Cmd::Bench { tokens } => {
            let (client, _events) = open(&paths).await?;
            let cfg = Config::load(&paths)?;
            let name = cli.profile.unwrap_or_else(|| Config::resolve_profile(&paths, &cfg.session.default_profile));
            if name.is_empty() {
                bail!("no model profile yet; start lostra and press Ctrl+P to add one from a model file");
            }
            setup::bench(&paths, &client, &name, tokens).await?;
        }
        Cmd::Sessions => {
            let (client, _events) = open(&paths).await?;
            for s in client.get::<Vec<Session>>("sessions", json!({})).await? {
                println!("{}  {}", s.id, s.title);
            }
        }
        Cmd::Export { session, path, plain, branch } => {
            let (client, _events) = open(&paths).await?;
            let path = std::path::absolute(path)?;
            let json_path = path.extension().is_some_and(|e| e == "json");
            let (format, passphrase) = match plain {
                true if !setup::ask_yes("This file will be readable by anyone who gets it. Continue?")? => return Ok(()),
                true => (if json_path { "json" } else { "markdown" }, String::new()),
                false => {
                    let first = setup::ask_secret("Passphrase for the file: ")?;
                    if first != setup::ask_secret("Again: ")? {
                        bail!("the two passphrases differ");
                    }
                    ("age", first)
                }
            };
            client
                .call("export", json!({"session": session, "path": path, "format": format, "branch": branch, "passphrase": passphrase}))
                .await?;
            println!("{}", path.display());
        }
        Cmd::Import { path } => {
            let (client, _events) = open(&paths).await?;
            let path = std::path::absolute(path)?;
            let mut head = [0u8; 18];
            let sealed = std::fs::File::open(&path)?.read_exact(&mut head).is_ok() && &head == b"age-encryption.org";
            let passphrase = if sealed { setup::ask_secret("Passphrase of the file: ")? } else { String::new() };
            let s: Session = client.get("import", json!({"path": path, "passphrase": passphrase})).await?;
            println!("{}  {}", s.id, s.title);
        }
        Cmd::Config { action } => {
            let cfg = Config::load(&paths)?;
            for name in Config::profile_names(&paths) {
                Config::profile(&paths, &name)?;
            }
            match action.as_str() {
                "check" => println!("ok"),
                "show" => print!("{}", toml::to_string_pretty(&cfg)?),
                "default" => print!("{DEFAULT_CONFIG}"),
                _ => bail!("use `config check`, `config show` or `config default`"),
            }
        }
        Cmd::Passwd => {
            let (client, _events) = open(&paths).await?;
            let old = setup::ask_secret("Current passphrase or recovery code: ")?;
            let new = setup::ask_secret("New passphrase: ")?;
            if new != setup::ask_secret("Again: ")? {
                bail!("the two passphrases differ");
            }
            client.call("vault.passphrase", json!({"old": old, "new": new})).await?;
            println!("Changed.");
        }
        Cmd::Keyring => {
            let (client, _events) = open(&paths).await?;
            client.call("vault.keyring", json!({})).await?;
            println!("Lostra now unlocks with your desktop keyring.");
        }
        Cmd::Reset {
            keep_all_profiles,
            yes,
        } => reset(&paths, keep_all_profiles, yes).await?,
        Cmd::Lock | Cmd::Stop => {
            if let Some((client, _events)) = Client::try_connect(&paths).await {
                client.call(if matches!(command, Cmd::Lock) { "lock" } else { "engine.stop" }, json!({})).await?;
            }
        }
    }
    Ok(())
}

async fn reset(paths: &Paths, keep_all_profiles: bool, yes: bool) -> Result<()> {
    let cfg = Config::load(paths).ok();
    let active = cfg
        .as_ref()
        .map(|c| Config::resolve_profile(paths, &c.session.default_profile))
        .unwrap_or_default();
    let removed_profiles: Vec<String> = if keep_all_profiles {
        Vec::new()
    } else {
        Config::profile_names(paths)
            .into_iter()
            .filter(|n| active.is_empty() || n != &active)
            .collect()
    };
    if !yes {
        eprintln!("This wipes all chats, attachments, and vault.toml.");
        if !removed_profiles.is_empty() {
            eprintln!("It also removes profiles: {}", removed_profiles.join(", "));
        }
        if !setup::ask_yes("Continue?")? {
            return Ok(());
        }
    }
    if let Some((client, _events)) = Client::try_connect(paths).await {
        client.call("vault.reset", json!({})).await?;
    } else {
        lostra::vault::Vault::reset_files(&paths.data)?;
    }
    for name in &removed_profiles {
        let file = paths.config.join("profiles").join(format!("{name}.toml"));
        if file.exists() {
            std::fs::remove_file(&file)?;
        }
    }
    Config::set(
        paths,
        "config.toml",
        &["security", "unlock"],
        toml::Value::Array(vec![
            toml::Value::String("keyring".into()),
            toml::Value::String("passphrase".into()),
        ]),
    )?;
    println!("Wiped chats, attachments, and vault.");
    if !removed_profiles.is_empty() {
        println!("Removed profiles: {}", removed_profiles.join(", "));
    }
    if !active.is_empty() && !keep_all_profiles {
        println!("Kept profile: {active}");
    }
    println!("Set security.unlock = [\"keyring\", \"passphrase\"].");
    println!("Run `lostra` and press Enter once to create a fresh keyring-encrypted vault.");
    Ok(())
}

async fn ext(paths: &Paths, action: &str, names: &[String]) -> Result<()> {
    let cfg = Config::load(paths)?;
    if action != "list" && names.is_empty() {
        bail!("name an extension, for example `lostra ext {action} companions`");
    }
    match action {
        "list" => {
            let here = extensions::installed(paths);
            here.iter().for_each(|e| println!("{:<20} {:<9} installed  {}", e.id, e.version, e.about));
            for e in extensions::store(&cfg).await? {
                match here.iter().find(|h| h.id == e.id) {
                    None => println!("{:<20} {:<9} in store   {}", e.id, e.version, e.about),
                    Some(h) if h.files != e.files => println!("{:<20} {:<9} update     lostra ext add {}", e.id, e.version, e.id),
                    Some(_) => {}
                }
            }
        }
        "add" => {
            for name in names {
                let folder = lostra::config::expand(name);
                println!("{}", if folder.join("extension.toml").is_file() {
                    extensions::add_folder(paths, &folder)?
                } else {
                    let ext = extensions::store(&cfg).await?.into_iter().find(|e| e.id == *name).with_context(|| format!("the store has no extension {name:?}"))?;
                    extensions::add(paths, &cfg, &ext).await?
                });
            }
        }
        "remove" => {
            for name in names {
                println!("{}", extensions::remove(paths, name)?);
            }
        }
        "pack" => print!("{}", extensions::pack(names)?),
        _ => bail!("use list, add, remove or pack"),
    }
    Ok(())
}

async fn models(paths: &Paths, action: &str, name: Option<String>) -> Result<()> {
    let cfg = Config::load(paths)?;
    let named = || name.clone().context("name a profile, for example `lostra models list`");
    match action {
        "list" => {
            for profile in Config::profile_names(paths).into_iter().filter(|p| name.as_ref().is_none_or(|n| n == p)) {
                println!("{profile}");
                for file in setup::needed(&Config::profile(paths, &profile)?) {
                    match cfg.find_model(file) {
                        Ok(path) => println!("  {:>6.1} GiB  {}", std::fs::metadata(&path)?.len() as f64 / (1u64 << 30) as f64, path.display()),
                        Err(_) => println!("  missing     {file}"),
                    }
                }
            }
        }
        "pull" => {
            for d in setup::downloads(&Config::profile(paths, &named()?)?) {
                setup::pull(&cfg, &d).await?;
            }
        }
        "verify" => {
            for d in setup::downloads(&Config::profile(paths, &named()?)?) {
                setup::verify(&cfg, &d).await?;
            }
        }
        "rm" => {
            // Only Lostra's own download folder: files elsewhere may belong to other programs.
            let dir = setup::download_dir(&cfg)?;
            let dir_real = dir.canonicalize().ok();
            let p = Config::profile(paths, &named()?)?;
            for f in setup::needed(&p) {
                let rel = std::path::Path::new(f);
                if rel.is_absolute() || rel.components().any(|c| matches!(c, std::path::Component::ParentDir)) {
                    continue;
                }
                let path = dir.join(rel);
                if !path.exists() {
                    continue;
                }
                if let Some(root) = &dir_real
                    && path.canonicalize().ok().is_none_or(|real| !real.starts_with(root))
                {
                    continue;
                }
                if setup::ask_yes(&format!("Delete {}?", path.display()))? {
                    std::fs::remove_file(&path)?;
                }
            }
        }
        _ => bail!("use list, pull, verify or rm"),
    }
    Ok(())
}

async fn ask(paths: &Paths, profile: Option<String>, mut prompt: String, resume: bool, think: Option<String>, files: Vec<PathBuf>) -> Result<()> {
    if !std::io::stdin().is_terminal() {
        let mut piped = String::new();
        std::io::stdin().read_to_string(&mut piped)?;
        if !piped.trim().is_empty() {
            prompt = format!("{prompt}\n\n{piped}");
        }
    }
    if prompt.trim().is_empty() && files.is_empty() {
        bail!("nothing to ask");
    }
    let (client, mut events) = open(paths).await?;
    let latest = if resume {
        client
            .get::<Vec<Session>>("sessions", json!({}))
            .await?
            .into_iter()
            .filter(|s| !s.archived)
            .max_by_key(|s| s.updated)
    } else {
        None
    };
    let session = match latest {
        Some(s) => s.id,
        None => client.get::<Session>("session.create", json!({"profile": profile})).await?.id,
    };
    if let Some(think) = think {
        client.call("session.update", json!({"session": session, "think": think})).await?;
    }
    let scope = Scope { cwd: std::env::current_dir().ok(), ..Default::default() };
    let mut parts: Vec<Part> = Vec::new();
    for file in files {
        let path = std::path::absolute(&file)?;
        let v = client.call("attach", json!({"session": session, "path": path})).await?;
        if let Some(pages) = v["choose_pages"].as_u64() {
            bail!("{} has {pages} pages; attach it in the chat, where you can pick pages", file.display());
        }
        parts.extend(serde_json::from_value::<Vec<Part>>(v["parts"].clone())?);
    }
    client.call("send", json!({"session": session, "text": prompt, "parts": parts, "scope": scope})).await?;
    let mut out = std::io::stdout();
    while let Some(e) = events.recv().await {
        match e {
            Event::Text { session: s, text } if s == session => {
                write!(out, "{text}")?;
                out.flush()?;
            }
            Event::Message { session: s, data } if s == session => note_tools(&data),
            Event::Approval { data } if data.session == session => {
                let allow = std::io::stdin().is_terminal() && {
                    eprintln!("\n{}:\n{}", data.tool, data.preview);
                    setup::ask_yes("Allow?")?
                };
                client.call("approve", json!({"id": data.id, "allow": allow})).await?;
            }
            Event::TurnEnd { session: s, error } if s == session => {
                println!();
                return error.map_or(Ok(()), |e| bail!("{e}"));
            }
            Event::Resync => {
                let status = client.call("status", json!({})).await?;
                let still_busy = status["busy"].as_array().is_some_and(|b| b.iter().any(|x| x.as_str() == Some(session.as_str())));
                if !still_busy {
                    let v = client.call("session.get", json!({"session": session})).await?;
                    if let Some(msgs) = v["messages"].as_array()
                        && let Some(last) = msgs.last()
                        && last["role"] == "assistant"
                    {
                        let m: Message = serde_json::from_value(last.clone())?;
                        println!("\n[resynced]\n{}", m.text());
                    }
                    return Ok(());
                }
            }
            _ => {}
        }
    }
    bail!("lostrad closed the connection")
}

fn note_tools(m: &Message) {
    for part in &m.parts {
        match part {
            Part::ToolCall { name, args, .. } => eprintln!("[{name} {}]", lostra::context::clip(args, 200)),
            Part::ToolResult { name, ok: false, text, .. } => eprintln!("[{name} failed: {}]", lostra::context::clip(text, 200)),
            _ => {}
        }
    }
}

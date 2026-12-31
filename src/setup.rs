//! First run, model downloads and the health check.
use crate::client::Client;
use crate::config::{Config, Download, Paths, Profile, expand};
use crate::engine::engine_binary;
use anyhow::{Context, Result, bail};
use futures_util::StreamExt;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::io::{IsTerminal, Read, Write};
use std::path::{Path, PathBuf};
use std::process::Command;
use toml::Value as Toml;

const GIB: u64 = 1 << 30;

/// (used, total) MiB of the first GPU.
pub async fn vram() -> Option<(u64, u64)> {
    let out = tokio::process::Command::new("nvidia-smi")
        .args([
            "--query-gpu=memory.used,memory.total",
            "--format=csv,noheader,nounits",
        ])
        .output()
        .await
        .ok()?;
    let text = String::from_utf8(out.stdout).ok()?;
    let (used, total) = text.lines().next()?.split_once(',')?;
    Some((used.trim().parse().ok()?, total.trim().parse().ok()?))
}

fn ram_gib() -> u64 {
    let info = std::fs::read_to_string("/proc/meminfo").unwrap_or_default();
    let kib: u64 = info
        .lines()
        .next()
        .and_then(|l| l.split_whitespace().nth(1)?.parse().ok())
        .unwrap_or(0);
    // Round up: the kernel keeps a little of the installed memory for itself.
    kib.div_ceil(1 << 20)
}

// Terminal prompts

pub fn ask_line(prompt: &str) -> Result<String> {
    eprint!("{prompt}");
    let mut line = String::new();
    if std::io::stdin().read_line(&mut line)? == 0 {
        bail!("no input");
    }
    Ok(line.trim().to_string())
}

pub fn ask_yes(prompt: &str) -> Result<bool> {
    Ok(ask_line(&format!("{prompt} [y/N] "))?.eq_ignore_ascii_case("y"))
}

struct NoEcho(libc::termios);
impl Drop for NoEcho {
    fn drop(&mut self) {
        unsafe { libc::tcsetattr(0, libc::TCSANOW, &self.0) };
        eprintln!();
    }
}

pub fn ask_secret(prompt: &str) -> Result<String> {
    let _quiet = if std::io::stdin().is_terminal() {
        unsafe {
            let mut t: libc::termios = std::mem::zeroed();
            libc::tcgetattr(0, &mut t);
            let old = t;
            t.c_lflag &= !libc::ECHO;
            libc::tcsetattr(0, libc::TCSANOW, &t);
            Some(NoEcho(old))
        }
    } else {
        None
    };
    ask_line(prompt)
}

pub async fn unlock(client: &Client) -> Result<()> {
    let status = client.call("status", json!({})).await?;
    if status["vault"] == json!(false) {
        bail!("no vault yet; run `lostra setup` or start `lostra`");
    }
    if status["unlocked"] == json!(true) || client.call("unlock", json!({})).await.is_ok() {
        return Ok(());
    }
    let passphrase = ask_secret("Passphrase: ")?;
    client
        .call("unlock", json!({"passphrase": passphrase}))
        .await?;
    Ok(())
}

// Models

pub fn download_dir(cfg: &Config) -> Result<PathBuf> {
    Ok(expand(
        cfg.models.dirs.first().context("models.dirs is empty")?,
    ))
}

/// Size and SHA-256 that Hugging Face records for a file.
async fn expected(http: &reqwest::Client, d: &Download) -> Result<(u64, String)> {
    let url = format!(
        "https://huggingface.co/api/models/{}/paths-info/main",
        d.repo
    );
    let files: Value = http
        .post(url)
        .json(&json!({"paths": [d.file]}))
        .send()
        .await?
        .error_for_status()?
        .json()
        .await?;
    let f = &files[0];
    let sha = f["lfs"]["oid"]
        .as_str()
        .with_context(|| format!("{} is not in {}", d.file, d.repo))?;
    Ok((f["size"].as_u64().context("no size")?, sha.to_string()))
}

fn hash(path: &Path) -> Result<String> {
    let mut file = std::fs::File::open(path)?;
    let mut sha = Sha256::new();
    let mut buffer = vec![0; 1 << 20];
    loop {
        match file.read(&mut buffer)? {
            0 => break,
            n => sha.update(&buffer[..n]),
        }
    }
    Ok(sha.finalize().iter().map(|b| format!("{b:02x}")).collect())
}

pub async fn pull(cfg: &Config, d: &Download) -> Result<()> {
    if let Ok(path) = cfg.find_model(&d.file) {
        eprintln!("{} is already at {}", d.file, path.display());
        return Ok(());
    }
    let rel = Path::new(&d.file);
    if d.file.is_empty()
        || rel.is_absolute()
        || rel
            .components()
            .any(|c| matches!(c, std::path::Component::ParentDir))
    {
        bail!("invalid download file path {:?}", d.file);
    }
    let http = reqwest::Client::builder()
        .connect_timeout(std::time::Duration::from_secs(20))
        .build()?;
    let (size, sha) = expected(&http, d).await?;
    let dir = download_dir(cfg)?;
    let dest = dir.join(rel);
    if let Some(parent) = dest.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let part = dir.join(format!("{}.part", d.file));
    let mut file = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(&part)?;
    let mut have = file.metadata()?.len();
    if have < size {
        let free = free_bytes(&dir)?;
        if free < size - have {
            bail!(
                "{} needs {:.1} GiB but {} has {:.1} GiB free",
                d.file,
                (size - have) as f64 / GIB as f64,
                dir.display(),
                free as f64 / GIB as f64
            );
        }
        let url = format!("https://huggingface.co/{}/resolve/main/{}", d.repo, d.file);
        let response = http
            .get(url)
            .header("Range", format!("bytes={have}-"))
            .send()
            .await?
            .error_for_status()?;
        if have > 0 && response.status() != 206 {
            file.set_len(0)?; // the server ignored the range and sends everything
            have = 0;
        }
        let mut stream = response.bytes_stream();
        let mut shown = u64::MAX;
        while let Some(chunk) = stream.next().await {
            let chunk = chunk.context("download interrupted; run the same command to resume")?;
            file.write_all(&chunk)?;
            have += chunk.len() as u64;
            if have * 1000 / size != shown {
                shown = have * 1000 / size;
                eprint!(
                    "\r{}  {:.1}%  {:.1}/{:.1} GiB ",
                    d.file,
                    shown as f64 / 10.0,
                    have as f64 / GIB as f64,
                    size as f64 / GIB as f64
                );
            }
        }
        eprintln!();
    }
    file.sync_all()?;
    eprintln!("checking {}", d.file);
    let hashed = part.clone();
    if tokio::task::spawn_blocking(move || hash(&hashed)).await?? != sha {
        std::fs::remove_file(&part)?;
        bail!(
            "{} did not match its checksum and was removed; run the command again",
            d.file
        );
    }
    std::fs::rename(&part, dest)?;
    Ok(())
}

pub async fn verify(cfg: &Config, d: &Download) -> Result<()> {
    let path = cfg.find_model(&d.file)?;
    let (_, sha) = expected(&reqwest::Client::new(), d).await?;
    let got = tokio::task::spawn_blocking(move || hash(&path)).await??;
    if got != sha {
        bail!("{} does not match its checksum", d.file);
    }
    println!("ok  {}", d.file);
    Ok(())
}

fn free_bytes(dir: &Path) -> Result<u64> {
    let path = std::ffi::CString::new(dir.as_os_str().as_encoded_bytes())?;
    unsafe {
        let mut s: libc::statvfs = std::mem::zeroed();
        if libc::statvfs(path.as_ptr(), &mut s) != 0 {
            return Err(std::io::Error::last_os_error().into());
        }
        Ok(s.f_bavail * s.f_frsize)
    }
}

/// Files a profile needs, from its own settings (they can differ from its download list).
pub fn needed(p: &Profile) -> Vec<&String> {
    std::iter::once(&p.model)
        .chain(p.ngram_table.as_ref().filter(|s| !s.is_empty()))
        .chain(p.draft_model.as_ref().filter(|s| !s.is_empty()))
        .chain(p.mmproj.as_ref().filter(|s| p.vision && !s.is_empty()))
        .collect()
}

/// Download list for a profile, substituting its chosen n-gram table when set.
pub fn downloads(p: &Profile) -> Vec<Download> {
    p.download
        .iter()
        .cloned()
        .map(|mut d| {
            if d.file.contains("ngram-table")
                && let Some(table) = &p.ngram_table
            {
                d.file = table.clone();
            }
            d
        })
        .collect()
}

// Setup

pub async fn setup(paths: &Paths, models: Option<PathBuf>, config_only: bool) -> Result<()> {
    if let Some(dir) = models {
        let dir = dir
            .canonicalize()
            .with_context(|| format!("{} does not exist", dir.display()))?;
        let mut dirs = vec![Toml::String(dir.display().to_string())];
        dirs.extend(
            Config::load(paths)?
                .models
                .dirs
                .into_iter()
                .filter(|d| expand(d) != dir)
                .map(Toml::String),
        );
        Config::set(paths, "config.toml", &["models", "dirs"], Toml::Array(dirs))?;
    }
    let cfg = Config::load(paths)?;
    let ram = ram_gib();
    match vram().await {
        Some((used, total)) => println!("GPU    {total} MiB, {used} MiB in use"),
        None => println!("GPU    none found with nvidia-smi"),
    }
    println!("RAM    {ram} GiB");
    let names = Config::profile_names(paths);
    let mut missing = Vec::new();
    let active = Config::resolve_profile(paths, &cfg.session.default_profile);
    if names.is_empty() {
        println!("Profiles none yet; start lostra and press Ctrl+P to add a model from a file");
        if config_only {
            return Ok(());
        }
    } else {
        for d in downloads(&Config::profile(paths, &active)?) {
            match cfg.find_model(&d.file) {
                Ok(path) => println!("Model  {}", path.display()),
                Err(_) => missing.push(d),
            }
        }
        if config_only {
            for d in &missing {
                println!("Missing {}/{}", d.repo, d.file);
            }
            return Ok(());
        }
        if !missing.is_empty() {
            println!("To download into {}:", download_dir(&cfg)?.display());
            missing.iter().for_each(|d| println!("  {}", d.file));
            if ask_yes("Download now?")? {
                for d in &missing {
                    pull(&cfg, d).await?;
                }
            }
        }
    }
    let (client, _events) = Client::connect(paths).await?;
    if client.call("status", json!({})).await?["vault"] == json!(false) {
        println!(
            "\nEverything Lostra stores is encrypted on disk. Press Enter to unlock automatically via your desktop keyring, or enter a passphrase (8+ characters)."
        );
        let first = ask_secret("Passphrase (Enter for keyring): ")?;
        if !first.is_empty() && first != ask_secret("Again: ")? {
            bail!("the two passphrases differ");
        }
        let made = client
            .call(
                "vault.create",
                json!({"passphrase": first, "keyring": true}),
            )
            .await?;
        println!(
            "\nRecovery code: {}\nWrite it down. Without access and this code, your chats cannot be recovered.",
            made["recovery"].as_str().unwrap_or("")
        );
        if made["keyring"] == json!(true) {
            println!("Auto-unlock enabled via your desktop keyring.");
        } else if let Some(err) = made["keyring_error"].as_str() {
            println!("Desktop keyring was not enabled: {err}");
        }
    } else {
        unlock(&client).await?;
    }
    if names.is_empty() {
        println!("Ready. Start with `lostra` and press Ctrl+P to add a model profile.");
        return Ok(());
    }
    if missing.is_empty()
        && let Ok(p) = Config::profile(paths, &active)
        && needed(&p).into_iter().all(|f| cfg.find_model(f).is_ok())
        && ask_yes("Load the model and test the full context now? This takes a few minutes")?
    {
        bench(paths, &client, &active, None).await?;
    }
    println!("Ready. Start with `lostra`.");
    Ok(())
}

pub async fn bench(
    paths: &Paths,
    client: &Client,
    profile: &str,
    tokens: Option<u64>,
) -> Result<()> {
    let full = tokens.is_none();
    let r = client
        .call("bench", json!({"profile": profile, "tokens": tokens}))
        .await?;
    let n = |k: &str| r[k].as_f64().unwrap_or(0.0);
    println!(
        "{profile}: {} prompt tokens, read {:.0} tok/s, wrote {:.1} tok/s, VRAM peak {} MiB",
        r["prompt_tokens"],
        n("prefill_tps"),
        n("decode_tps"),
        r["vram_peak_mib"]
    );
    if full {
        let measured = Toml::try_from(serde_json::from_value::<crate::config::Measured>(r)?)?;
        Config::set(
            paths,
            &format!("profiles/{profile}.toml"),
            &["measured"],
            measured,
        )?;
    }
    Ok(())
}

// Doctor

fn have(program: &str) -> bool {
    std::env::split_paths(&std::env::var_os("PATH").unwrap_or_default())
        .any(|d| d.join(program).is_file())
}

/// Swap areas that can hold readable text after shutdown. zram lives in RAM and dm-crypt is encrypted.
fn plain_swap() -> Vec<String> {
    let swaps = std::fs::read_to_string("/proc/swaps").unwrap_or_default();
    let run = |c: &str, a: &[&str]| {
        Command::new(c)
            .args(a)
            .output()
            .map(|o| String::from_utf8_lossy(&o.stdout).into_owned())
            .unwrap_or_default()
    };
    swaps
        .lines()
        .skip(1)
        .filter_map(|l| l.split_whitespace().next())
        .filter(|s| !s.starts_with("/dev/zram"))
        .filter(|s| {
            let source = if s.starts_with("/dev/") {
                s.to_string()
            } else {
                run("findmnt", &["-nvo", "SOURCE", "-T", s])
                    .trim()
                    .to_string()
            };
            !run("lsblk", &["-snro", "TYPE", &source])
                .lines()
                .any(|t| t == "crypt")
        })
        .map(str::to_string)
        .collect()
}

pub async fn doctor(paths: &Paths) -> Result<bool> {
    let mut fine = true;
    let mut line = |ok: bool, what: &str, detail: String, required: bool| {
        fine &= ok || !required;
        println!(
            "{}  {what:<14} {detail}",
            if ok {
                "ok  "
            } else if required {
                "FAIL"
            } else {
                "warn"
            }
        );
    };
    let cfg = match Config::load(paths) {
        Ok(cfg) => cfg,
        Err(e) => {
            line(false, "config", format!("{e:#}"), true);
            return Ok(false);
        }
    };
    line(
        true,
        "config",
        paths.config.join("config.toml").display().to_string(),
        true,
    );
    match vram().await {
        Some((used, total)) => line(
            true,
            "GPU",
            format!(
                "{used} of {total} MiB in use; what the desktop uses is not free for the expert cache"
            ),
            true,
        ),
        None => line(false, "GPU", "nvidia-smi found no card".into(), true),
    }
    let ram = ram_gib();
    line(
        ram >= 47,
        "RAM",
        format!("{ram} GiB (48 GiB or more keeps the n-gram table in memory)"),
        false,
    );
    let names = Config::profile_names(paths);
    if names.is_empty() {
        line(
            false,
            "profiles",
            "none yet; start lostra and press Ctrl+P to add one from a model file".into(),
            false,
        );
    }
    for name in names {
        let main = name == cfg.session.default_profile;
        let check = || -> Result<String> {
            let p = Config::profile(paths, &name)?;
            let bin = engine_binary(&cfg, p.engine)?;
            for file in needed(&p) {
                cfg.find_model(file)?;
            }
            Ok(match &p.measured {
                Some(m) => format!(
                    "{}; measured {:.1} tok/s at {} tokens, {} MiB",
                    bin.display(),
                    m.decode_tps,
                    m.prompt_tokens,
                    m.vram_peak_mib
                ),
                None => format!("{}; not measured yet (lostra bench)", bin.display()),
            })
        };
        match check() {
            Ok(text) => line(true, &name, text, main),
            Err(e) => line(false, &name, format!("{e:#}"), main),
        }
    }
    for (program, why, required) in [
        ("bwrap", "shell tool sandbox", true),
        ("ffmpeg", "video", false),
        ("pdftotext", "PDFs", false),
        ("magick", "HEIC and SVG images", false),
        ("secret-tool", "keyring unlock", false),
    ] {
        line(have(program), program, why.into(), required);
    }
    let copy = ["wl-copy", "xclip"].into_iter().find(|p| have(p));
    line(
        copy.is_some(),
        "clipboard",
        copy.unwrap_or("only OSC 52; install wl-clipboard or xclip")
            .into(),
        false,
    );
    let swap = plain_swap();
    let advice = if swap.is_empty() {
        "none that keeps readable text".into()
    } else {
        format!(
            "{} is not encrypted; chat text can end up there",
            swap.join(", ")
        )
    };
    line(swap.is_empty(), "swap", advice, false);
    let search = crate::web::search(&cfg, "arch linux", 1).await;
    line(
        search.is_ok(),
        "web search",
        search.map_or_else(|e| format!("{e:#}"), |_| cfg.web.searxng_url.clone()),
        false,
    );
    let http = reqwest::Client::builder()
        .no_proxy()
        .timeout(std::time::Duration::from_secs(4))
        .build()?;
    let scrape = http.get(&cfg.web.firecrawl_url).send().await.is_ok();
    let detail = if scrape {
        "reachable"
    } else {
        "not reachable; pages are read over plain HTTP instead"
    };
    line(
        scrape,
        "firecrawl",
        format!("{} {detail}", cfg.web.firecrawl_url),
        false,
    );
    if cfg.rea.enabled {
        let ghidra_ok = cfg.rea.ghidra_home.is_empty() || expand(&cfg.rea.ghidra_home).is_dir();
        match (crate::rea::resolve_launcher(&cfg.rea), ghidra_ok) {
            (Ok(_), true) => {
                let ghidra = if cfg.rea.ghidra_home.is_empty() {
                    "auto".into()
                } else {
                    cfg.rea.ghidra_home.clone()
                };
                line(
                    true,
                    "rea",
                    format!(
                        "{}; catalog {}, pack {}, ghidra {ghidra}",
                        crate::rea::detect_summary(&cfg.rea),
                        cfg.rea.catalog,
                        cfg.rea.pack
                    ),
                    false,
                );
            }
            (Err(e), _) => line(false, "rea", format!("{e:#}"), false),
            (Ok(_), false) => line(
                false,
                "rea",
                format!("ghidra_home {} does not exist", cfg.rea.ghidra_home),
                false,
            ),
        }
    } else {
        line(
            true,
            "rea",
            format!(
                "disabled (enable with /rea on; {})",
                crate::rea::detect_summary(&cfg.rea)
            ),
            false,
        );
    }
    Ok(fine)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn downloads_follow_chosen_ngram_table() {
        let mut prof: Profile = Config::template(crate::config::EngineKind::Ninfer)
            .try_into()
            .unwrap();
        let q8 = "Qwen4-35B-A3B-ngram-table-Q8_0-ninfer-v3.ninfer";
        let bf16 = "Qwen4-35B-A3B-ngram-table-BF16-ninfer-v3.ninfer";
        prof.download = vec![Download {
            repo: "example/repo".into(),
            file: q8.into(),
        }];
        prof.ngram_table = Some(bf16.into());
        assert!(downloads(&prof).iter().any(|d| d.file == bf16));
        assert!(!downloads(&prof).iter().any(|d| d.file == q8));
    }
}

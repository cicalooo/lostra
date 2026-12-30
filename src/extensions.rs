//! Extensions: bundles of skills, personalities, prompt templates and themes. Only text, nothing that Lostra starts.
//! Installing copies the files into the config folder. A receipt in extensions/ remembers which, and how they looked.
use crate::config::{Config, Paths, Personality, expand, private_dir, write_private};
use anyhow::{Context, Result, bail, ensure};
use futures_util::StreamExt;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;
use std::time::Duration;

const MAX_FILES: usize = 100;
const MAX_FILE: usize = 256 << 10;
const MAX_DOWNLOAD: usize = 1 << 20;

/// An entry of the store's list, a receipt, and (without `files`) the extension.toml an author writes.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Extension {
    pub id: String,
    pub name: String,
    pub version: String,
    pub about: String,
    pub author: String,
    pub license: String,
    /// Path below the config folder, and its SHA-256.
    #[serde(default)]
    pub files: BTreeMap<String, String>,
}

#[derive(Serialize, Deserialize)]
struct Index {
    #[serde(default)]
    extension: Vec<Extension>,
}

type Files = BTreeMap<String, Vec<u8>>;

fn hash(bytes: &[u8]) -> String {
    Sha256::digest(bytes).iter().map(|b| format!("{b:02x}")).collect()
}

fn plain(word: &str) -> bool {
    !word.is_empty() && !word.starts_with('.') && word.chars().all(|c| c.is_ascii_alphanumeric() || "._-".contains(c))
}

/// The kind and name a file belongs to. None for every other place: settings, profiles and rules are out of reach.
fn part_of(path: &str) -> Option<(&'static str, &str)> {
    let parts: Vec<&str> = path.split('/').collect();
    if !parts.iter().all(|p| plain(p)) {
        return None;
    }
    match parts.as_slice() {
        ["skills", name, _, ..] => Some(("skill", name)),
        ["personalities", file] => Some(("personality", file.strip_suffix(".toml")?)),
        ["prompts", file] => Some(("template", file.strip_suffix(".md")?)),
        ["themes", file] => Some(("theme", file.strip_suffix(".toml")?)),
        _ => None,
    }
}

impl Extension {
    fn check(&self) -> Result<()> {
        ensure!(plain(&self.id), "bad extension id {:?}", self.id);
        let words = [&self.name, &self.version, &self.about, &self.author, &self.license];
        ensure!(!words.iter().any(|w| w.is_empty() || w.contains(char::is_control)), "{}: name, version, about, author and license need one line each", self.id);
        ensure!((1..=MAX_FILES).contains(&self.files.len()), "{}: an extension has 1 to {MAX_FILES} files", self.id);
        if let Some(bad) = self.files.keys().find(|f| part_of(f).is_none()) {
            bail!("{}: extensions cannot contain {bad}", self.id);
        }
        Ok(())
    }

    /// What it adds, such as "skill deploy".
    pub fn contents(&self) -> String {
        let parts: BTreeSet<String> = self.files.keys().filter_map(|f| part_of(f)).map(|(kind, name)| format!("{kind} {name}")).collect();
        parts.into_iter().collect::<Vec<_>>().join(", ")
    }
}

/// The files are the listed ones, and Lostra can use them.
fn check_files(ext: &Extension, files: &Files) -> Result<()> {
    ext.check()?;
    for (path, sum) in &ext.files {
        let bytes = files.get(path).filter(|b| hash(b) == *sum).with_context(|| format!("{path} differs from the store's list; try again in a few minutes"))?;
        ensure!(bytes.len() <= MAX_FILE, "{path} is larger than {} KiB", MAX_FILE >> 10);
        let text = std::str::from_utf8(bytes).with_context(|| format!("{path} is not text"))?;
        match part_of(path) {
            Some(("personality", name)) => {
                Config::personality_file(name)?;
                toml::from_str::<Personality>(text).with_context(|| format!("in {path}"))?;
            }
            Some(("skill", name)) => {
                let main = format!("skills/{name}/SKILL.md");
                ensure!(ext.files.contains_key(&main), "{main} is missing");
                ensure!(*path != main || crate::skills::described(text), "{path} needs a header with a description");
            }
            _ => {}
        }
    }
    Ok(())
}

/// Read an extension from an author's folder.
fn read_folder(folder: &Path) -> Result<(Extension, Files)> {
    let manifest = folder.join("extension.toml");
    let text = std::fs::read_to_string(&manifest).with_context(|| format!("read {}", manifest.display()))?;
    let mut ext: Extension = toml::from_str(&text).with_context(|| format!("in {}", manifest.display()))?;
    let mut files = Files::new();
    let mut stack: Vec<_> = ["skills", "personalities", "prompts", "themes"].iter().map(|d| folder.join(d)).collect();
    while let Some(dir) = stack.pop() {
        for entry in std::fs::read_dir(dir).into_iter().flatten().flatten() {
            let (path, kind) = (entry.path(), entry.file_type()?);
            ensure!(!kind.is_symlink(), "{} is a link; extensions hold real files", path.display());
            if kind.is_dir() {
                stack.push(path);
            } else {
                let name = path.strip_prefix(folder)?.to_str().context("a file name is not valid text")?.to_string();
                files.insert(name, std::fs::read(&path)?);
            }
        }
    }
    ext.files = files.iter().map(|(path, bytes)| (path.clone(), hash(bytes))).collect();
    check_files(&ext, &files)?;
    Ok((ext, files))
}

/// The store's list for these folders.
pub fn pack(folders: &[String]) -> Result<String> {
    let extension = folders.iter().map(|f| Ok(read_folder(Path::new(f))?.0)).collect::<Result<_>>()?;
    Ok(toml::to_string(&Index { extension })?)
}

pub fn installed(paths: &Paths) -> Vec<Extension> {
    let mut found: Vec<Extension> = std::fs::read_dir(paths.config.join("extensions"))
        .into_iter()
        .flatten()
        .flatten()
        .filter_map(|e| toml::from_str(&std::fs::read_to_string(e.path()).ok()?).ok())
        .filter(|e: &Extension| e.check().is_ok())
        .collect();
    found.sort_by(|a, b| a.id.cmp(&b.id));
    found
}

/// Delete installed files. Those the user has changed since then stay, and are returned.
fn clear(paths: &Paths, files: &BTreeMap<String, String>) -> Result<Vec<String>> {
    let mut kept = Vec::new();
    for (name, sum) in files {
        let path = paths.config.join(name);
        match std::fs::read(&path) {
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Ok(bytes) if hash(&bytes) == *sum => {
                std::fs::remove_file(&path)?;
                // The folders of a skill, as far as they are empty now.
                for dir in path.ancestors().skip(1).take(name.split('/').count().saturating_sub(2)) {
                    let _ = std::fs::remove_dir(dir);
                }
            }
            Ok(_) => kept.push(name.clone()),
            Err(e) => return Err(e).with_context(|| format!("read {}", path.display())),
        }
    }
    Ok(kept)
}

/// Settings that name a file which is gone go back to their defaults: without its theme the window would not open.
fn settle(paths: &Paths, files: &BTreeMap<String, String>) -> Result<()> {
    let cfg = Config::load(paths)?;
    let gone = |file: String| files.contains_key(&file) && !paths.config.join(&file).exists();
    if gone(format!("themes/{}.toml", cfg.ui.theme)) {
        Config::edit(paths, "config.toml", &[(&["ui", "theme"], None)])?;
    }
    if gone(format!("personalities/{}.toml", cfg.session.default_personality)) {
        Config::edit(paths, "config.toml", &[(&["session", "default_personality"], None)])?;
    }
    Ok(())
}

fn install(paths: &Paths, ext: &Extension, files: &Files) -> Result<Vec<String>> {
    check_files(ext, files)?;
    let old = installed(paths).into_iter().find(|e| e.id == ext.id).map(|e| e.files).unwrap_or_default();
    if let Some(taken) = ext.files.keys().find(|f| !old.contains_key(*f) && paths.config.join(f).symlink_metadata().is_ok()) {
        bail!("you already have {taken}; rename or delete it first. Nothing was installed");
    }
    // The receipt comes first, so that an interrupted install can be repeated or removed.
    private_dir(&paths.config.join("extensions"))?;
    write_private(&paths.config.join(format!("extensions/{}.toml", ext.id)), toml::to_string(ext)?.as_bytes())?;
    let kept = clear(paths, &old)?;
    for name in ext.files.keys().filter(|f| !kept.contains(f)) {
        let path = paths.config.join(name);
        std::fs::create_dir_all(path.parent().context("no parent")?)?;
        write_private(&path, &files[name])?;
    }
    settle(paths, &old)?;
    Ok(kept)
}

fn said(what: String, kept: &[String]) -> String {
    if kept.is_empty() { what } else { format!("{what}. Kept what you changed: {}", kept.join(", ")) }
}

pub fn remove(paths: &Paths, id: &str) -> Result<String> {
    let ext = installed(paths).into_iter().find(|e| e.id == id).with_context(|| format!("no extension {id:?} is installed"))?;
    let kept = clear(paths, &ext.files)?;
    settle(paths, &ext.files)?;
    std::fs::remove_file(paths.config.join(format!("extensions/{id}.toml")))?;
    Ok(said(format!("Removed {}", ext.name), &kept))
}

/// Install or update from an author's folder.
pub fn add_folder(paths: &Paths, folder: &Path) -> Result<String> {
    let (ext, files) = read_folder(folder)?;
    let kept = install(paths, &ext, &files)?;
    Ok(said(format!("Installed {}: {}", ext.name, ext.contents()), &kept))
}

// The store

/// Read an https address, or a file for a list of your own.
async fn get(place: &str) -> Result<Vec<u8>> {
    if !place.starts_with("https://") {
        ensure!(!place.contains("://"), "the list of extensions has to be an https:// address or a file");
        return std::fs::read(expand(place)).with_context(|| format!("read {place}"));
    }
    let client = reqwest::Client::builder().https_only(true).timeout(Duration::from_secs(20)).build()?;
    let reply = client.get(place).send().await.and_then(reqwest::Response::error_for_status).context("the extension store did not answer")?;
    let (mut out, mut body) = (Vec::new(), reply.bytes_stream());
    while let Some(piece) = body.next().await {
        out.extend_from_slice(&piece?);
        ensure!(out.len() <= MAX_DOWNLOAD, "{place} is too large");
    }
    Ok(out)
}

/// What the store offers.
pub async fn store(cfg: &Config) -> Result<Vec<Extension>> {
    let bytes = get(&cfg.extensions.index).await?;
    let index: Index = toml::from_str(std::str::from_utf8(&bytes)?).context("the store's list cannot be read")?;
    Ok(index.extension.into_iter().filter(|e| e.check().is_ok()).collect())
}

/// One file of an offered extension. It lies beside the list, in the extension's folder.
pub async fn file(cfg: &Config, ext: &Extension, path: &str) -> Result<Vec<u8>> {
    ext.check()?;
    let sum = ext.files.get(path).with_context(|| format!("{} has no file {path}", ext.name))?;
    let base = cfg.extensions.index.rsplit_once('/').map_or(".", |i| i.0);
    let bytes = get(&format!("{base}/{}/{path}", ext.id)).await?;
    ensure!(hash(&bytes) == *sum, "{path} differs from the store's list; try again in a few minutes");
    Ok(bytes)
}

/// Install or update from the store.
pub async fn add(paths: &Paths, cfg: &Config, ext: &Extension) -> Result<String> {
    let load: Vec<_> = ext.files.keys().map(|path| async move { anyhow::Ok((path.clone(), file(cfg, ext, path).await?)) }).collect();
    let files = futures_util::future::try_join_all(load).await?.into_iter().collect();
    let kept = install(paths, ext, &files)?;
    Ok(said(format!("Installed {}: {}", ext.name, ext.contents()), &kept))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn write(path: &Path, text: &str) {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, text).unwrap();
    }

    #[tokio::test]
    async fn install_update_and_remove_leave_the_users_files_alone() {
        let dir = tempfile::tempdir().unwrap();
        let p = crate::config::test_paths(dir.path());
        let shop = dir.path().join("shop");
        let folder = shop.join("demo");
        let here = |f: &str| p.config.join(f);
        let manifest = |v: &str| format!("id = \"demo\"\nname = \"Demo\"\nversion = \"{v}\"\nabout = \"A\"\nauthor = \"B\"\nlicense = \"MIT\"\n");
        write(&folder.join("extension.toml"), &manifest("1"));
        write(&folder.join("skills/ship/SKILL.md"), "---\ndescription: Ship\n---\nGo");
        write(&folder.join("skills/ship/docs/a.md"), "one");
        write(&folder.join("personalities/cook.toml"), "prompt = \"Cook\"\n");
        write(&folder.join("themes/plum.toml"), "x = 1\n");
        let list = |shop: &Path| write(&shop.join("index.toml"), &pack(&[shop.join("demo").display().to_string()]).unwrap());
        list(&shop);
        let mut cfg = Config::load(&p).unwrap();
        cfg.extensions.index = shop.join("index.toml").display().to_string();

        // A file the user already has stops everything.
        write(&here("personalities/cook.toml"), "prompt = \"mine\"\n");
        let one = store(&cfg).await.unwrap().remove(0);
        assert_eq!(one.contents(), "personality cook, skill ship, theme plum");
        assert!(add(&p, &cfg, &one).await.unwrap_err().to_string().contains("personalities/cook.toml"));
        assert!(installed(&p).is_empty() && !here("skills/ship").exists());
        std::fs::remove_file(here("personalities/cook.toml")).unwrap();

        add(&p, &cfg, &one).await.unwrap();
        assert_eq!(installed(&p), std::slice::from_ref(&one));
        assert_eq!(crate::skills::find(&cfg, &p, None).iter().filter(|s| s.name == "ship").count(), 1);
        for (key, value) in [(["ui", "theme"], "plum"), (["session", "default_personality"], "cook")] {
            Config::set(&p, "config.toml", &key, toml::Value::String(value.into())).unwrap();
        }
        // The list is newer than the files beside it.
        write(&folder.join("skills/ship/docs/a.md"), "two");
        assert!(add(&p, &cfg, &one).await.is_err());
        assert_eq!(std::fs::read_to_string(here("skills/ship/docs/a.md")).unwrap(), "one", "a failed update changes nothing");

        // An update replaces files, drops old ones, and keeps what the user changed.
        write(&folder.join("extension.toml"), &manifest("2"));
        std::fs::remove_file(folder.join("themes/plum.toml")).unwrap();
        write(&folder.join("personalities/cook.toml"), "prompt = \"Chef\"\n");
        list(&shop);
        Config::set(&p, &Config::personality_file("cook").unwrap(), &["verbosity"], toml::Value::String("high".into())).unwrap();
        let two = store(&cfg).await.unwrap().remove(0);
        assert!(add(&p, &cfg, &two).await.unwrap().contains("Kept what you changed: personalities/cook.toml"));
        assert_eq!(std::fs::read_to_string(here("skills/ship/docs/a.md")).unwrap(), "two");
        assert_eq!(Config::personality(&p, "cook").unwrap().prompt, "Cook");
        let now = Config::load(&p).unwrap();
        assert_eq!((now.ui.theme.as_str(), now.session.default_personality.as_str()), ("lostra-dusk", "cook"), "the dropped theme is not in use any more");

        assert!(remove(&p, "demo").unwrap().contains("cook.toml"));
        assert!(installed(&p).is_empty() && !here("skills/ship").exists() && here("skills").exists() && here("personalities/cook.toml").exists());
        assert!(remove(&p, "demo").is_err());
    }

    #[test]
    fn only_text_in_known_places_is_accepted() {
        for good in ["skills/a/SKILL.md", "skills/a/docs/b.py", "personalities/a.toml", "prompts/a.md", "themes/a.toml"] {
            assert!(part_of(good).is_some(), "{good}");
        }
        for bad in ["config.toml", "profiles/a.toml", "RULES.md", "skills/a", "skills/../config.toml", "skills/a/../../RULES.md", "skills/a/.env", "/etc/passwd", "prompts/a/b.md", "personalities/a.md", "skills//x", "themes/a b.toml"] {
            assert!(part_of(bad).is_none(), "{bad}");
        }
        let ext = |path: &str, text: &str| {
            let files = Files::from([(path.to_string(), text.as_bytes().to_vec())]);
            let word = || "x".to_string();
            let e = Extension { id: word(), name: word(), version: word(), about: word(), author: word(), license: word(), files: files.iter().map(|(p, b)| (p.clone(), hash(b))).collect() };
            check_files(&e, &files)
        };
        assert!(ext("personalities/a.toml", "prompt = \"x\"").is_ok());
        for (path, text) in [("personalities/a.toml", "oops = 1"), ("personalities/off.toml", "prompt = \"x\""), ("skills/a/SKILL.md", "no header"), ("skills/a/other.md", "x"), ("RULES.md", "x")] {
            assert!(ext(path, text).is_err(), "{path}");
        }
    }

    /// Run `cargo run -q --bin lostra -- ext pack extensions/*/ > extensions/index.toml` after a change to an extension.
    #[test]
    fn the_stores_list_matches_its_folders() {
        let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("extensions");
        let mut folders: Vec<String> = std::fs::read_dir(&root).unwrap().flatten().filter(|e| e.path().is_dir()).map(|e| e.path().display().to_string()).collect();
        folders.sort();
        for folder in &folders {
            assert_eq!(Path::new(folder).file_name().unwrap().to_str().unwrap(), read_folder(Path::new(folder)).unwrap().0.id, "the folder is named after the id");
        }
        assert_eq!(std::fs::read_to_string(root.join("index.toml")).unwrap(), pack(&folders).unwrap(), "extensions/index.toml is out of date");
    }
}

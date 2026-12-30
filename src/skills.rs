//! Agent Skills: folders with a SKILL.md. The model sees each name and description, and loads the rest when it needs it.
use crate::config::{Config, Paths, expand};
use crate::context::clip;
use anyhow::{Context, Result};
use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};

const MAX_FILE: u64 = 256 << 10;

#[derive(Clone, Debug)]
pub struct Skill {
    /// The folder's name, as the Agent Skills format asks for.
    pub name: String,
    pub about: String,
    /// The real folder, with links resolved.
    pub dir: PathBuf,
    /// The author wants only the user to start it.
    pub manual: bool,
}

impl Skill {
    /// The instructions, with the folder their relative paths start in.
    pub fn text(&self) -> Result<String> {
        let file = self.dir.join("SKILL.md");
        let text = std::fs::read_to_string(&file).with_context(|| format!("read {}", file.display()))?;
        let body = split(&text).map_or(text, |s| s.1);
        Ok(format!("[skill {}; its files are in {}]\n\n{}", self.name, self.dir.display(), body.trim()))
    }
}

/// The header as far as skills use YAML: `key: value`, quoted, or continued on indented lines. Then the text below it.
fn split(text: &str) -> Option<(HashMap<String, String>, String)> {
    let text = text.trim_start_matches('\u{feff}').replace("\r\n", "\n");
    let (head, body) = text.strip_prefix("---\n")?.split_once("\n---")?;
    let mut keys: Vec<(String, String)> = Vec::new();
    for line in head.lines().filter(|l| !l.trim().is_empty()) {
        if line.starts_with([' ', '\t']) {
            if let Some((_, value)) = keys.last_mut() {
                value.push(' ');
                value.push_str(line.trim());
            }
        } else if let Some((key, value)) = line.split_once(':') {
            let value = value.trim();
            let block = value.starts_with(['>', '|']) && value.len() <= 3;
            keys.push((key.trim().into(), if block { "" } else { value }.into()));
        }
    }
    let plain = |v: String| {
        let v = v.trim();
        let inside = |q: char| v.strip_prefix(q).and_then(|v| v.strip_suffix(q));
        inside('"').map(|v| v.replace("\\\"", "\"")).or_else(|| inside('\'').map(|v| v.replace("''", "'"))).unwrap_or_else(|| v.into())
    };
    Some((keys.into_iter().map(|(k, v)| (k, plain(v))).collect(), body.split_once('\n').map_or("", |b| b.1).into()))
}

/// Whether a SKILL.md says when to use it.
pub fn described(text: &str) -> bool {
    split(text).is_some_and(|(head, _)| head.get("description").is_some_and(|d| !d.is_empty()))
}

/// Every skill: Lostra's own folder, the configured ones, then the working folder if `cfg` (already scoped) opens it.
/// The first of a name wins, so a project cannot replace one of the user's skills.
pub fn find(cfg: &Config, paths: &Paths, cwd: Option<&Path>) -> Vec<Skill> {
    let own = std::iter::once(paths.config.join("skills")).chain(cfg.skills.dirs.iter().map(|d| expand(d))).map(|d| (d, false));
    let project = cwd.map(|c| (c.join(".agents/skills"), true));
    let mut found = BTreeMap::new();
    for (folder, project) in own.chain(project) {
        for entry in std::fs::read_dir(folder).into_iter().flatten().flatten() {
            let (dir, file) = (entry.path(), entry.path().join("SKILL.md"));
            if project && [&dir, &file].iter().any(|p| crate::tools::resolve(cfg, &p.display().to_string()).is_err()) {
                continue;
            }
            if !std::fs::metadata(&file).is_ok_and(|m| m.is_file() && m.len() <= MAX_FILE) {
                continue;
            }
            let (Ok(name), Ok(dir), Ok(text)) = (entry.file_name().into_string(), dir.canonicalize(), std::fs::read_to_string(&file)) else { continue };
            let Some((mut head, _)) = split(&text) else { continue };
            // Without a description the model cannot know when to use it.
            let Some(about) = head.remove("description").filter(|d| !d.is_empty()) else { continue };
            let manual = head.get("disable-model-invocation").is_some_and(|v| v == "true");
            found.entry(name.clone()).or_insert(Skill { name, about: clip(&about, 1024), dir, manual });
        }
    }
    found.into_values().collect()
}

/// The skills the model is told about.
pub fn offered(cfg: &Config, paths: &Paths, cwd: Option<&Path>) -> Vec<Skill> {
    find(cfg, paths, cwd).into_iter().filter(|s| !s.manual && !cfg.skills.off.contains(&s.name)).collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn headers_are_read_as_people_write_them() {
        let about = |yaml: &str| split(&format!("---\nname: x\n{yaml}\n---\nBody\n")).unwrap().0.remove("description").unwrap();
        assert_eq!(about("description: Fix it: now"), "Fix it: now");
        assert_eq!(about("description: \"Say \\\"hi\\\"\""), "Say \"hi\"");
        assert_eq!(about("description: 'It''s'"), "It's");
        assert_eq!(about("description: >-\n  one\n  two\nmetadata:\n  author: me"), "one two");
        assert_eq!(split("---\r\ndescription: a\r\n---\r\nBody\r\n").unwrap().1, "Body\n");
        assert!(split("# No header").is_none());
    }

    #[test]
    fn skills_are_found_in_order_and_projects_need_an_open_folder() {
        let dir = tempfile::tempdir().unwrap();
        let p = crate::config::test_paths(dir.path());
        let mut cfg = Config::load(&p).unwrap();
        let (shared, work) = (dir.path().join("shared"), dir.path().join("work"));
        cfg.skills.dirs = vec![shared.display().to_string()];
        let add = |folder: PathBuf, head: &str| {
            std::fs::create_dir_all(&folder).unwrap();
            std::fs::write(folder.join("SKILL.md"), format!("---\n{head}\n---\nDo it.")).unwrap();
        };
        add(p.config.join("skills/a"), "description: mine");
        add(shared.join("a"), "description: shared");
        add(shared.join("b"), "description: by hand\ndisable-model-invocation: true");
        add(shared.join("silent"), "name: silent");
        add(work.join(".agents/skills/a"), "description: hijack");
        add(work.join(".agents/skills/c"), "description: project");
        add(dir.path().join("secret"), "description: outside");
        std::os::unix::fs::symlink(dir.path().join("secret"), work.join(".agents/skills/link")).unwrap();

        let names = |s: Vec<Skill>| s.into_iter().map(|s| format!("{} {}", s.name, s.about)).collect::<Vec<_>>();
        cfg.tools.roots = vec![];
        assert_eq!(names(find(&cfg, &p, Some(&work))), ["a mine", "b by hand"], "a closed folder adds nothing");
        cfg.tools.roots = vec![work.display().to_string()];
        assert_eq!(names(find(&cfg, &p, Some(&work))), ["a mine", "b by hand", "c project"]);
        cfg.skills.off = vec!["a".into()];
        assert_eq!(names(offered(&cfg, &p, Some(&work))), ["c project"]);
        let text = find(&cfg, &p, None)[0].text().unwrap();
        assert!(text.contains("skills/a]") && text.ends_with("\n\nDo it."), "{text}");
    }
}

//! Native integration with REA (`https://github.com/morluto/rea`, npm package `rea-agents`).
use crate::config::{Config, McpServer, Permission, Rea, expand};
use crate::context::clip;
use anyhow::{Result, bail};
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

pub const BUNDLED_BIN: &str = "/usr/lib/lostra/helpers/rea/bin/rea";

pub const PACKS: &[(&str, &str)] = &[
    ("all", "every tool family in the installed REA version"),
    ("native", "ELF, Mach-O, PE headers and native binary inspection"),
    ("web", "browser, Electron, and JavaScript runtime inspection"),
    ("android", "APK, ADB, and apktool analysis"),
    ("dotnet", "managed .NET assembly inspection"),
    ("firmware", "firmware, UEFI, and direct disassembly"),
    ("files", "archives, installers, and package inspection"),
    ("evidence", "saved Evidence bundles and analysis views"),
    ("custom", "use the families list below"),
];

pub fn pack_families(pack: &str) -> Option<&'static str> {
    match pack {
        "native" => Some("native,session"),
        "web" => Some("browser,electron,javascript-runtime,session"),
        "android" => Some("android,adb,apktool,session"),
        "dotnet" => Some("managed,session"),
        "firmware" => Some("firmware,uefi,direct,session"),
        "files" => Some("artifact,session"),
        "evidence" => Some("application,session"),
        _ => None,
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Launcher {
    Configured(String, Vec<String>),
    Bundled(PathBuf),
    Path(PathBuf),
    Npx,
}

impl Launcher {
    fn into_command_args(self) -> (String, Vec<String>) {
        match self {
            Self::Configured(cmd, args) => (cmd, args),
            Self::Bundled(p) | Self::Path(p) => (p.display().to_string(), vec!["mcp".into()]),
            Self::Npx => ("npx".into(), vec!["-y".into(), "rea-agents@latest".into(), "mcp".into()]),
        }
    }
}

fn find_in_path(program: &str) -> Option<PathBuf> {
    std::env::split_paths(&std::env::var_os("PATH")?)
        .map(|d| d.join(program))
        .find(|p| p.is_file())
}

pub fn resolve_launcher(cfg: &Rea) -> Result<Launcher> {
    if !cfg.command.is_empty() {
        let path = expand(&cfg.command);
        if cfg.command.contains('/') && !path.exists() {
            bail!("{} does not exist", cfg.command);
        }
        let is_js = path.extension().is_some_and(|e| e == "mjs" || e == "js");
        let resolved = path.display().to_string();
        return Ok(if is_js {
            Launcher::Configured("node".into(), vec![resolved, "mcp".into()])
        } else {
            Launcher::Configured(resolved, vec!["mcp".into()])
        });
    }
    let bundled = Path::new(BUNDLED_BIN);
    if bundled.is_file() {
        return Ok(Launcher::Bundled(bundled.to_path_buf()));
    }
    for name in ["rea", "rea-agents"] {
        if let Some(p) = find_in_path(name) {
            return Ok(Launcher::Path(p));
        }
    }
    if find_in_path("npx").is_some() {
        return Ok(Launcher::Npx);
    }
    bail!("REA is not installed; install with `npm i -g rea-agents`, build `packaging/aur/lostra-rea`, or install Node.js/npx")
}

pub fn detect_summary(cfg: &Rea) -> String {
    match resolve_launcher(cfg) {
        Ok(Launcher::Configured(cmd, args)) if cmd == "node" => format!("configured: node {}", args.first().map(String::as_str).unwrap_or("")),
        Ok(Launcher::Configured(cmd, _)) => format!("configured: {cmd}"),
        Ok(Launcher::Bundled(p)) => format!("bundled: {}", p.display()),
        Ok(Launcher::Path(p)) => format!("found: {}", p.display()),
        Ok(Launcher::Npx) => "via npx (rea-agents@latest)".into(),
        Err(_) => "not installed".into(),
    }
}

pub fn effective_mcp(cfg: &Config) -> (BTreeMap<String, McpServer>, Vec<String>) {
    let mut servers: BTreeMap<String, McpServer> = cfg
        .mcp
        .iter()
        .filter(|(_, s)| s.permission != Permission::Deny)
        .map(|(k, v)| (k.clone(), v.clone()))
        .collect();
    let mut problems = Vec::new();
    if cfg.rea.enabled && cfg.rea.permission != Permission::Deny && !cfg.mcp.contains_key("rea") {
        match resolve_launcher(&cfg.rea) {
            Ok(launcher) => {
                let is_npx = matches!(launcher, Launcher::Npx);
                let (command, args) = launcher.into_command_args();
                let mut env = BTreeMap::new();
                env.insert("REA_MCP_TOOL_CATALOG_PROFILE".into(), cfg.rea.catalog.clone());
                env.insert("REA_MCP_OUTPUT_SCHEMA_PROFILE".into(), "off".into());
                if cfg.rea.pack == "custom" {
                    let list: Vec<&str> = cfg.rea.families.iter().map(|s| s.trim()).filter(|s| !s.is_empty()).collect();
                    if !list.is_empty() {
                        env.insert("REA_MCP_TOOL_FAMILIES".into(), list.join(","));
                    }
                } else if let Some(families) = pack_families(&cfg.rea.pack) {
                    env.insert("REA_MCP_TOOL_FAMILIES".into(), families.into());
                }
                if !cfg.rea.ghidra_home.is_empty() {
                    env.insert("GHIDRA_INSTALL_DIR".into(), expand(&cfg.rea.ghidra_home).display().to_string());
                }
                let startup = if is_npx { cfg.rea.startup_timeout_seconds.max(60) } else { cfg.rea.startup_timeout_seconds };
                servers.insert(
                    "rea".into(),
                    McpServer {
                        command,
                        args,
                        env,
                        permission: cfg.rea.permission,
                        timeout_seconds: Some(cfg.rea.timeout_seconds),
                        startup_timeout_seconds: Some(startup),
                    },
                );
            }
            Err(e) => problems.push(format!("REA: {e:#}")),
        }
    }
    (servers, problems)
}

pub fn prompt_guidance(cfg: &Rea, server_instructions: Option<&str>) -> String {
    let mut out = String::from(
        "Use rea__* tools when inspecting built binaries, packages, APKs, Electron/JavaScript apps, web captures, or firmware—skip REA for ordinary source repositories.\n\
Always pass absolute paths to REA tools.",
    );
    if cfg.catalog == "hot-cold" {
        out.push_str("\nThe catalog is in hot-cold mode: call rea__discover_tools with keywords or exact tool names to load domain tools on demand; they become available on the next round.");
    }
    if let Some(extra) = server_instructions.map(str::trim).filter(|s| !s.is_empty()) {
        out.push('\n');
        out.push_str(&clip(extra, 1500));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::test_paths;

    #[test]
    fn pack_families_maps_known_packs() {
        assert_eq!(pack_families("native"), Some("native,session"));
        assert_eq!(pack_families("web"), Some("browser,electron,javascript-runtime,session"));
        assert_eq!(pack_families("android"), Some("android,adb,apktool,session"));
        assert_eq!(pack_families("dotnet"), Some("managed,session"));
        assert_eq!(pack_families("firmware"), Some("firmware,uefi,direct,session"));
        assert_eq!(pack_families("files"), Some("artifact,session"));
        assert_eq!(pack_families("evidence"), Some("application,session"));
        assert_eq!(pack_families("all"), None);
        assert_eq!(pack_families("custom"), None);
    }

    #[test]
    fn resolve_launcher_handles_configured_binary_js_and_missing() {
        let dir = tempfile::tempdir().unwrap();
        let bin = dir.path().join("rea-bin");
        let script = dir.path().join("rea.mjs");
        std::fs::write(&bin, "").unwrap();
        std::fs::write(&script, "").unwrap();
        let mut cfg = Config::load(&test_paths(dir.path())).unwrap().rea;

        cfg.command = bin.display().to_string();
        assert_eq!(resolve_launcher(&cfg).unwrap(), Launcher::Configured(bin.display().to_string(), vec!["mcp".into()]));

        cfg.command = script.display().to_string();
        assert_eq!(
            resolve_launcher(&cfg).unwrap(),
            Launcher::Configured("node".into(), vec![script.display().to_string(), "mcp".into()])
        );

        cfg.command = dir.path().join("missing").display().to_string();
        assert!(resolve_launcher(&cfg).is_err());
    }

    #[test]
    fn effective_mcp_respects_enabled_pack_custom_ghidra_and_manual_override() {
        let dir = tempfile::tempdir().unwrap();
        let bin = dir.path().join("rea-bin");
        std::fs::write(&bin, "").unwrap();
        let mut cfg = Config::load(&test_paths(dir.path())).unwrap();
        cfg.rea.command = bin.display().to_string();

        let (servers, problems) = effective_mcp(&cfg);
        assert!(!servers.contains_key("rea") && problems.is_empty());

        cfg.rea.enabled = true;
        cfg.rea.pack = "native".into();
        cfg.rea.ghidra_home = "/opt/ghidra".into();
        cfg.rea.timeout_seconds = 600;
        cfg.rea.startup_timeout_seconds = 45;
        let (servers, problems) = effective_mcp(&cfg);
        assert!(problems.is_empty());
        let rea = &servers["rea"];
        assert_eq!(rea.env.get("REA_MCP_TOOL_CATALOG_PROFILE").map(String::as_str), Some("hot-cold"));
        assert_eq!(rea.env.get("REA_MCP_OUTPUT_SCHEMA_PROFILE").map(String::as_str), Some("off"));
        assert_eq!(rea.env.get("REA_MCP_TOOL_FAMILIES").map(String::as_str), Some("native,session"));
        assert_eq!(rea.env.get("GHIDRA_INSTALL_DIR").map(String::as_str), Some("/opt/ghidra"));
        assert_eq!((rea.timeout_seconds, rea.startup_timeout_seconds), (Some(600), Some(45)));

        cfg.rea.pack = "custom".into();
        cfg.rea.families = vec!["artifact".into(), " ".into(), "session".into()];
        let (servers, _) = effective_mcp(&cfg);
        assert_eq!(servers["rea"].env.get("REA_MCP_TOOL_FAMILIES").map(String::as_str), Some("artifact,session"));

        cfg.mcp.insert(
            "rea".into(),
            McpServer {
                command: "manual-rea".into(),
                args: vec!["--flag".into()],
                env: BTreeMap::new(),
                permission: Permission::Allow,
                timeout_seconds: None,
                startup_timeout_seconds: None,
            },
        );
        let (servers, _) = effective_mcp(&cfg);
        assert_eq!(servers["rea"].command, "manual-rea");
    }
}

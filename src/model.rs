//! Model file path cleaning, header inspection (NInfer, GGUF, Basalt), and sibling/name helpers.
use crate::config::EngineKind;
use serde_json::Value;
use std::fs::File;
use std::io::{BufReader, Read, Seek};
use std::path::{Path, PathBuf};

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ModelInfo {
    pub engine: Option<EngineKind>,
    pub name: Option<String>,
    pub is_moe: Option<bool>,
    pub vision: Option<bool>,
    pub spec: Option<String>,
    pub needs_ngram: bool,
    pub has_embedded_ngram: bool,
    /// GGUF `general.type`: "model", "mmproj", "imatrix", ...
    pub gguf_type: Option<String>,
    /// GGUF tensor names include a `.nextn.` (MTP head) block, so llama.cpp
    /// can self-draft with `--spec-type draft-mtp` and no external draft file.
    pub has_embedded_mtp: bool,
    pub is_table_only: bool,
    pub max_ctx: Option<usize>,
    pub file_bytes: u64,
}

/// Clean a pasted or dragged path: strip quotes, decode `file://` URLs, and unescape `\ `.
pub fn clean_path(text: &str) -> String {
    let t = text.trim().trim_matches(['\'', '"']);
    if t.starts_with("file://")
        && let Ok(url) = reqwest::Url::parse(t)
        && let Ok(path) = url.to_file_path()
    {
        return path.display().to_string();
    }
    if t.starts_with('/') || t.starts_with("~/") {
        return t.replace("\\ ", " ");
    }
    t.to_string()
}

/// Inspect a model file's header only (no full load or inference). Always returns best-effort info.
pub fn inspect(path: &Path) -> ModelInfo {
    let mut info = ModelInfo {
        file_bytes: std::fs::metadata(path).map_or(0, |m| m.len()),
        ..Default::default()
    };
    let parsed = File::open(path).ok().and_then(|file| {
        let mut reader = BufReader::new(file);
        let mut magic = [0u8; 8];
        reader.read_exact(&mut magic).ok()?;
        if &magic[..6] == b"NINFER" {
            inspect_ninfer(&mut reader, &mut info);
            Some(())
        } else if &magic[..4] == b"GGUF" {
            inspect_gguf(&mut reader, &magic, &mut info);
            Some(())
        } else if &magic == b"BASALTMF" {
            inspect_basalt(&mut reader, &mut info);
            Some(())
        } else {
            None
        }
    });
    if parsed.is_none() || info.engine.is_none() {
        info.engine = info.engine.or_else(|| {
            match path
                .extension()
                .and_then(|e| e.to_str())
                .unwrap_or("")
                .to_lowercase()
                .as_str()
            {
                "ninfer" => Some(EngineKind::Ninfer),
                "basalt" => Some(EngineKind::Basalt),
                "gguf" => Some(EngineKind::Llama),
                _ => None,
            }
        });
    }
    info
}

fn inspect_ninfer(reader: &mut BufReader<File>, info: &mut ModelInfo) {
    info.engine = Some(EngineKind::Ninfer);
    let mut len_buf = [0u8; 8];
    if reader.read_exact(&mut len_buf).is_err() {
        return;
    }
    let hdr_len = usize::try_from(u64::from_le_bytes(len_buf))
        .unwrap_or(8 << 20)
        .min(8 << 20);
    if hdr_len <= 16 {
        return;
    }
    let mut raw = vec![0u8; hdr_len - 16];
    if reader.read_exact(&mut raw).is_err() {
        return;
    }
    let Some((json_idx, root)) = find_ninfer_json(&raw) else {
        return;
    };
    info.name = root["metadata"]["name"].as_str().map(str::to_string);
    let Some(components) = root["components"].as_object() else {
        return;
    };
    // External v4 artifacts carry `components.ngram` / `components.engram` metadata descriptors
    // (`table_sha256`), whereas embedded tables include the `ngram/table` or `engram/table` tensor.
    let prefix = &raw[..json_idx];
    let has_table_tensor = prefix.windows(11).any(|w| w == b"ngram/table")
        || prefix.windows(12).any(|w| w == b"engram/table");
    let has_table_comp = components.contains_key("ngram") || components.contains_key("engram");
    let has_external_sha = ["ngram", "engram"].into_iter().any(|k| {
        components
            .get(k)
            .and_then(|c| c.get("config"))
            .and_then(|c| c.get("table_sha256"))
            .is_some()
    });
    info.is_table_only = !components.contains_key("text") && has_table_comp;
    info.has_embedded_ngram = has_table_tensor;
    let text_cfg = components
        .get("text")
        .and_then(|c| c.get("config"))
        .and_then(Value::as_object);
    if let Some(cfg) = text_cfg {
        let has_experts = |obj: &serde_json::Map<String, Value>| {
            [
                "num_experts",
                "num_local_experts",
                "n_routed_experts",
                "num_routed_experts",
            ]
            .into_iter()
            .any(|k| obj.get(k).and_then(Value::as_u64).is_some_and(|n| n > 1))
        };
        let moe = has_experts(cfg)
            || cfg
                .get("moe")
                .and_then(Value::as_object)
                .is_some_and(has_experts);
        info.is_moe = Some(moe);
        info.max_ctx = cfg
            .get("max_position_embeddings")
            .and_then(Value::as_u64)
            .map(|n| n as usize);
    }
    info.needs_ngram = !info.is_table_only
        && !has_table_tensor
        && (has_external_sha
            || has_table_comp
            || text_cfg.is_some_and(|cfg| {
                let model_type = cfg
                    .get("model_type")
                    .and_then(Value::as_str)
                    .unwrap_or("")
                    .to_lowercase();
                cfg.keys().any(|k| {
                    let k = k.to_lowercase();
                    k.contains("ngram") || k.contains("engram")
                }) || ["flash_next", "qwen4", "deepseek_v4", "hy4"]
                    .iter()
                    .any(|p| model_type.contains(p))
            }));
    info.vision = Some(components.contains_key("vision"));
    info.spec = [
        "dflash2", "dflash", "dspark", "dspine", "dfly2", "eagle3", "dmtp", "mtp",
    ]
    .into_iter()
    .find(|k| components.contains_key(*k))
    .map(str::to_string);
}

fn find_ninfer_json(raw: &[u8]) -> Option<(usize, Value)> {
    let mut pos = 0;
    while let Some(rel) = raw[pos..].iter().position(|b| *b == b'{') {
        let idx = pos + rel;
        if let Some(Ok(v)) = serde_json::Deserializer::from_slice(&raw[idx..])
            .into_iter::<Value>()
            .next()
            && v.get("components").is_some_and(Value::is_object)
        {
            return Some((idx, v));
        }
        pos = idx + 1;
    }
    None
}

fn read_u32(r: &mut impl Read) -> Option<u32> {
    let mut b = [0u8; 4];
    r.read_exact(&mut b).ok()?;
    Some(u32::from_le_bytes(b))
}

fn read_u64(r: &mut impl Read) -> Option<u64> {
    let mut b = [0u8; 8];
    r.read_exact(&mut b).ok()?;
    Some(u64::from_le_bytes(b))
}

fn read_gguf_string(r: &mut (impl Read + Seek), max_len: u64) -> Option<String> {
    let len = read_u64(r)?;
    if len > max_len {
        let _ = r.seek_relative(i64::try_from(len).ok()?);
        return None;
    }
    let mut buf = vec![0u8; len as usize];
    r.read_exact(&mut buf).ok()?;
    String::from_utf8(buf).ok()
}

fn skip_gguf_value(r: &mut (impl Read + Seek), val_type: u32) -> Option<()> {
    let mut budget = 1_000_000usize;
    skip_gguf_value_inner(r, val_type, 0, &mut budget)
}

fn skip_gguf_value_inner(
    r: &mut (impl Read + Seek),
    val_type: u32,
    depth: usize,
    budget: &mut usize,
) -> Option<()> {
    if depth > 8 || *budget == 0 {
        return None;
    }
    *budget -= 1;
    let fixed = match val_type {
        0 | 1 | 7 => Some(1i64),
        2 | 3 => Some(2),
        4..=6 => Some(4),
        10..=12 => Some(8),
        _ => None,
    };
    if let Some(n) = fixed {
        return r.seek_relative(n).ok();
    }
    match val_type {
        8 => {
            let len = read_u64(r)?;
            r.seek_relative(i64::try_from(len).ok()?).ok()
        }
        9 => {
            let elem = read_u32(r)?;
            let count = usize::try_from(read_u64(r)?).ok()?;
            if count > *budget {
                return None;
            }
            for _ in 0..count {
                skip_gguf_value_inner(r, elem, depth + 1, budget)?;
            }
            Some(())
        }
        _ => None,
    }
}

fn read_gguf_int(r: &mut (impl Read + Seek), val_type: u32) -> Option<u64> {
    match val_type {
        0 => {
            let mut b = [0u8; 1];
            r.read_exact(&mut b).ok()?;
            Some(u64::from(b[0]))
        }
        2 => {
            let mut b = [0u8; 2];
            r.read_exact(&mut b).ok()?;
            Some(u64::from(u16::from_le_bytes(b)))
        }
        4 => read_u32(r).map(u64::from),
        5 => {
            let mut b = [0u8; 4];
            r.read_exact(&mut b).ok()?;
            u64::try_from(i32::from_le_bytes(b)).ok()
        }
        10 => read_u64(r),
        11 => {
            let mut b = [0u8; 8];
            r.read_exact(&mut b).ok()?;
            u64::try_from(i64::from_le_bytes(b)).ok()
        }
        _ => {
            skip_gguf_value(r, val_type)?;
            None
        }
    }
}

fn inspect_gguf(reader: &mut BufReader<File>, magic: &[u8; 8], info: &mut ModelInfo) {
    let version = u32::from_le_bytes([magic[4], magic[5], magic[6], magic[7]]);
    if !matches!(version, 2 | 3) {
        return;
    }
    let (Some(tensor_count), Some(kv_count)) = (read_u64(reader), read_u64(reader)) else {
        return;
    };
    info.engine = Some(EngineKind::Llama);
    let mut saw_arch = false;
    let mut kv_complete = true;
    for _ in 0..kv_count.min(4096) {
        let (Some(key), Some(val_type)) = (read_gguf_string(reader, 4096), read_u32(reader)) else {
            kv_complete = false;
            break;
        };
        if key == "general.name" && val_type == 8 {
            info.name = read_gguf_string(reader, 4096);
        } else if key == "general.type" && val_type == 8 {
            info.gguf_type = read_gguf_string(reader, 4096);
        } else if key == "general.architecture" && val_type == 8 {
            saw_arch = read_gguf_string(reader, 4096).is_some();
        } else if key.ends_with(".expert_count") {
            if let Some(n) = read_gguf_int(reader, val_type) {
                info.is_moe = Some(n > 1);
            }
        } else if key.ends_with(".context_length") {
            if let Some(n) = read_gguf_int(reader, val_type) {
                info.max_ctx = usize::try_from(n).ok();
            }
        } else if skip_gguf_value(reader, val_type).is_none() {
            kv_complete = false;
            break;
        }
    }
    if saw_arch && info.is_moe.is_none() {
        info.is_moe = Some(false);
    }
    // Tensor infos follow the KV pairs; scan names only (header-sized reads)
    // for a NextN/MTP block so an embedded-speculative model is recognised.
    if kv_complete && tensor_count <= 100_000 {
        for _ in 0..tensor_count {
            let Some(name) = read_gguf_string(reader, 4096) else {
                break;
            };
            if name.contains(".nextn.") || name.starts_with("mtp.") {
                info.has_embedded_mtp = true;
                break;
            }
            let Some(ndims) = read_u32(reader) else { break };
            // dims (ndims * u64) + type (u32) + offset (u64)
            let skip = i64::from(ndims).saturating_mul(8).saturating_add(12);
            if reader.seek_relative(skip).is_err() {
                break;
            }
        }
    }
}

fn inspect_basalt(reader: &mut BufReader<File>, info: &mut ModelInfo) {
    info.engine = Some(EngineKind::Basalt);
    let (Some(_version), Some(count)) = (read_u32(reader), read_u32(reader)) else {
        return;
    };
    let count = count.min(256);
    if reader.seek_relative(48).is_err() {
        return;
    }
    let mut names = Vec::with_capacity(count as usize);
    let mut entry = [0u8; 128];
    for _ in 0..count {
        if reader.read_exact(&mut entry).is_err() {
            break;
        }
        let end = entry[..64].iter().position(|b| *b == 0).unwrap_or(64);
        if let Ok(name) = std::str::from_utf8(&entry[..end]) {
            names.push(name.to_string());
        }
    }
    info.is_moe = Some(
        names
            .iter()
            .any(|n| n == "experts" || n == "experts.layout"),
    );
    info.vision = Some(names.iter().any(|n| n.starts_with("vision/")));
    info.needs_ngram = names.iter().any(|n| {
        let lower = n.to_lowercase();
        lower.contains("ple") || lower.contains("ngram") || lower == "hc8"
    });
}

/// Find a matching companion N-gram/Engram `.ninfer` table beside `model`,
/// requiring at least 4 matching leading stem chars to avoid cross-family pairing.
pub fn sibling_table(model: &Path) -> Option<PathBuf> {
    let dir = model.parent()?;
    let stem = model.file_stem()?.to_string_lossy().to_lowercase();
    std::fs::read_dir(dir)
        .ok()?
        .flatten()
        .map(|e| e.path())
        .filter(|p| p != model && p.is_file())
        .filter_map(|p| {
            let name = p.file_name()?.to_string_lossy().to_lowercase();
            let ext_ok = p
                .extension()
                .is_some_and(|e| e.to_string_lossy().eq_ignore_ascii_case("ninfer"));
            if !ext_ok || (!name.contains("ngram") && !name.contains("engram")) {
                return None;
            }
            let other = p.file_stem()?.to_string_lossy().to_lowercase();
            let shared = stem
                .chars()
                .zip(other.chars())
                .take_while(|(a, b)| a == b)
                .count();
            (shared >= 4).then_some((shared, p))
        })
        .max_by_key(|(shared, _)| *shared)
        .map(|(_, p)| p)
}

/// Find a matching companion file (such as an `mmproj` `.gguf` or `ngram-table` `.ninfer`) beside `model`.
pub fn sibling_aux(model: &Path, needle: &str, ext: &str) -> Option<PathBuf> {
    let dir = model.parent()?;
    let stem = model.file_stem()?.to_string_lossy().to_lowercase();
    let needle = needle.to_lowercase();
    let ext = ext.to_lowercase();
    std::fs::read_dir(dir)
        .ok()?
        .flatten()
        .map(|e| e.path())
        .filter(|p| p != model && p.is_file())
        .filter(|p| {
            let name = p
                .file_name()
                .map_or_else(String::new, |n| n.to_string_lossy().to_lowercase());
            name.contains(&needle)
                && p.extension()
                    .is_some_and(|e| e.to_string_lossy().to_lowercase() == ext)
        })
        .max_by_key(|p| {
            let other = p
                .file_stem()
                .map_or_else(String::new, |n| n.to_string_lossy().to_lowercase());
            stem.chars()
                .zip(other.chars())
                .take_while(|(a, b)| a == b)
                .count()
        })
}

/// Clean profile name derived from model metadata or filename (`[a-z0-9.-_]`, at most 36 chars).
pub fn suggested_name(path: &Path, info: &ModelInfo) -> String {
    let raw = info
        .name
        .as_deref()
        .filter(|n| !n.trim().is_empty())
        .or_else(|| path.file_stem().and_then(|s| s.to_str()))
        .unwrap_or("model");
    let mut slug = raw.to_lowercase();
    for suffix in [
        "-ninferall-v4",
        "-ninferall-v3",
        "-ninferall",
        "-ninfer-v4",
        "-ninfer-v3",
        "-ninfer",
    ] {
        if let Some(s) = slug.strip_suffix(suffix) {
            slug = s.to_string();
        }
    }
    let mut out = String::new();
    let mut dash = false;
    for c in slug.chars() {
        if c.is_ascii_alphanumeric() || c == '.' || c == '_' {
            out.push(c);
            dash = false;
        } else if !out.is_empty() && !dash {
            out.push('-');
            dash = true;
        }
    }
    let trimmed = out.trim_matches(['-', '.', '_']);
    let mut clipped: String = trimmed.chars().take(36).collect();
    while clipped.ends_with(['-', '.', '_']) {
        clipped.pop();
    }
    if clipped.is_empty() {
        "model".into()
    } else {
        clipped
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;

    #[test]
    fn clean_path_handles_file_urls_quotes_and_escapes() {
        let url = "file:///mnt/DATA/weights/ninfer/Muse-Glimmer-1.5-30B-Uncensored-NVFP4-ninferall-v4.ninfer";
        assert_eq!(
            clean_path(url),
            "/mnt/DATA/weights/ninfer/Muse-Glimmer-1.5-30B-Uncensored-NVFP4-ninferall-v4.ninfer"
        );
        assert_eq!(
            clean_path("  'file:///tmp/my%20model.gguf'  "),
            "/tmp/my model.gguf"
        );
        assert_eq!(clean_path("/tmp/my\\ model.gguf"), "/tmp/my model.gguf");
        assert_eq!(clean_path("model.ninfer"), "model.ninfer");
    }

    #[test]
    fn suggested_name_strips_suffixes_and_limits_chars() {
        let p = Path::new("/tmp/Muse-Glimmer-1.5-30B-Uncensored-NVFP4-ninferall-v4.ninfer");
        assert_eq!(
            suggested_name(p, &ModelInfo::default()),
            "muse-glimmer-1.5-30b-uncensored-nvfp"
        );
        let named = ModelInfo {
            name: Some("Muse Glimmer 1.5 30B!".into()),
            ..Default::default()
        };
        assert_eq!(suggested_name(p, &named), "muse-glimmer-1.5-30b");
    }

    fn write_ninfer_with_prefix(path: &Path, prefix: &[u8], json: &str) {
        let hdr_len = (16 + prefix.len() + json.len()) as u64;
        let mut f = File::create(path).unwrap();
        f.write_all(b"NINFER\x00\x04").unwrap();
        f.write_all(&hdr_len.to_le_bytes()).unwrap();
        f.write_all(prefix).unwrap();
        f.write_all(json.as_bytes()).unwrap();
    }

    fn write_ninfer(path: &Path, json: &str) {
        write_ninfer_with_prefix(path, &[0u8; 32], json);
    }

    #[test]
    fn inspects_dense_and_moe_ninfer_headers() {
        let dir = tempfile::tempdir().unwrap();
        let dense = dir.path().join("glimmer.ninfer");
        write_ninfer(
            &dense,
            r#"{"components":{"dflash2":{"target":"text"},"text":{"config":{"model_type":"muse_glimmer","max_position_embeddings":1048576}},"vision":{"target":"text"}},"metadata":{"name":"Glimmer"}}"#,
        );
        let d = inspect(&dense);
        assert_eq!(
            (
                d.engine,
                d.name.as_deref(),
                d.is_moe,
                d.vision,
                d.spec.as_deref(),
                d.needs_ngram,
                d.max_ctx
            ),
            (
                Some(EngineKind::Ninfer),
                Some("Glimmer"),
                Some(false),
                Some(true),
                Some("dflash2"),
                false,
                Some(1_048_576)
            )
        );
        assert!(!d.has_embedded_ngram);

        let moe = dir.path().join("qwen4.ninfer");
        write_ninfer(
            &moe,
            r#"{"components":{"mtp":{},"text":{"config":{"model_type":"qwen4_moe","num_experts":128,"max_position_embeddings":131072}}},"metadata":{"name":"Qwen4"}}"#,
        );
        let m = inspect(&moe);
        assert_eq!(
            (
                m.engine,
                m.is_moe,
                m.vision,
                m.spec.as_deref(),
                m.needs_ngram,
                m.has_embedded_ngram
            ),
            (
                Some(EngineKind::Ninfer),
                Some(true),
                Some(false),
                Some("mtp"),
                true,
                false
            )
        );

        let mistral5 = dir.path().join("nemochonk.ninfer");
        write_ninfer(
            &mistral5,
            r#"{"components":{"mtp":{},"text":{"config":{"model_type":"mistral5","moe":{"num_experts":512},"max_position_embeddings":1048576}},"vision":{}},"metadata":{"name":"NemoChonk"}}"#,
        );
        let n = inspect(&mistral5);
        assert_eq!(
            (
                n.engine,
                n.is_moe,
                n.vision,
                n.spec.as_deref(),
                n.needs_ngram,
                n.has_embedded_ngram,
                n.max_ctx
            ),
            (
                Some(EngineKind::Ninfer),
                Some(true),
                Some(true),
                Some("mtp"),
                false,
                false,
                Some(1_048_576)
            )
        );

        let hy4_embedded = dir.path().join("hy4-embedded.ninfer");
        write_ninfer_with_prefix(
            &hy4_embedded,
            b"engram/table\0",
            r#"{"components":{"dfly2":{},"engram":{},"text":{"config":{"model_type":"hy4_flash","n_routed_experts":512,"engram_head_dim":96,"max_position_embeddings":1048576}},"vision":{}},"metadata":{"name":"Hy4.1-flash-OrbitQuant-STQ-2bit"}}"#,
        );
        let h = inspect(&hy4_embedded);
        assert_eq!(
            (
                h.engine,
                h.is_moe,
                h.vision,
                h.spec.as_deref(),
                h.has_embedded_ngram,
                h.needs_ngram,
                h.is_table_only,
                h.max_ctx
            ),
            (
                Some(EngineKind::Ninfer),
                Some(true),
                Some(true),
                Some("dfly2"),
                true,
                false,
                false,
                Some(1_048_576)
            )
        );

        // External v4 descriptor (table_sha256, no `engram/table` tensor in binary prefix).
        let hy4_ext = dir.path().join("Hy4.1-flash-OrbitQuant-STQ-2bit-ninferall-v4.ninfer");
        write_ninfer(
            &hy4_ext,
            r#"{"components":{"dfly2":{},"engram":{"config":{"table_sha256":"abc"}},"text":{"config":{"model_type":"hy4_flash","n_routed_experts":512,"engram_head_dim":96,"max_position_embeddings":1048576}}},"metadata":{"name":"Hy4.1-flash"}}"#,
        );
        let hx = inspect(&hy4_ext);
        assert!(!hx.has_embedded_ngram && hx.needs_ngram && !hx.is_table_only);

        let qwen4_ext = dir.path().join("Qwen4-35B-A3B-Uncensored-DealignAI-Q4_K_M-ninferall-v4.ninfer");
        write_ninfer(
            &qwen4_ext,
            r#"{"components":{"dflash2":{},"mtp":{},"ngram":{"config":{"table_sha256":"def"}},"text":{"config":{"model_type":"qwen4_exp_text","num_experts":256,"max_position_embeddings":1048576}},"vision":{}},"metadata":{"name":"qwen4-35b-a3b-uncensored-dealignai"}}"#,
        );
        let qx = inspect(&qwen4_ext);
        assert!(!qx.has_embedded_ngram && qx.needs_ngram && !qx.is_table_only);

        // Table-only artifact (no `text` component).
        let hy4_table = dir.path().join("Hy4.1-flash-Engram-IQ4_NL-ninferall-v4.ninfer");
        write_ninfer_with_prefix(
            &hy4_table,
            b"engram/table\0",
            r#"{"components":{"engram":{"config":{"model_type":"hy4_flash_engram"}}}}"#,
        );
        let ht = inspect(&hy4_table);
        assert!(ht.is_table_only && !ht.needs_ngram);

        // sibling_table matches same-family table and refuses cross-family mismatch.
        assert_eq!(sibling_table(&hy4_ext), Some(hy4_table));
        assert_eq!(sibling_table(&qwen4_ext), None);
    }

    fn push_str(out: &mut Vec<u8>, s: &str) {
        out.extend_from_slice(&(s.len() as u64).to_le_bytes());
        out.extend_from_slice(s.as_bytes());
    }

    fn write_gguf(path: &Path, arch: &str, name: &str, experts: Option<u32>, ctx: u32) {
        let mut buf = Vec::new();
        buf.extend_from_slice(b"GGUF");
        buf.extend_from_slice(&3u32.to_le_bytes());
        buf.extend_from_slice(&0u64.to_le_bytes());
        let count = 3 + u64::from(experts.is_some());
        buf.extend_from_slice(&count.to_le_bytes());
        push_str(&mut buf, "general.architecture");
        buf.extend_from_slice(&8u32.to_le_bytes());
        push_str(&mut buf, arch);
        push_str(&mut buf, "general.name");
        buf.extend_from_slice(&8u32.to_le_bytes());
        push_str(&mut buf, name);
        push_str(&mut buf, &format!("{arch}.context_length"));
        buf.extend_from_slice(&4u32.to_le_bytes());
        buf.extend_from_slice(&ctx.to_le_bytes());
        if let Some(n) = experts {
            push_str(&mut buf, &format!("{arch}.expert_count"));
            buf.extend_from_slice(&4u32.to_le_bytes());
            buf.extend_from_slice(&n.to_le_bytes());
        }
        std::fs::write(path, buf).unwrap();
    }

    #[test]
    fn inspects_dense_and_moe_gguf_headers() {
        let dir = tempfile::tempdir().unwrap();
        let dense = dir.path().join("dense.gguf");
        write_gguf(&dense, "llama", "Dense 8B", None, 32768);
        let d = inspect(&dense);
        assert_eq!(
            (d.engine, d.name.as_deref(), d.is_moe, d.max_ctx),
            (
                Some(EngineKind::Llama),
                Some("Dense 8B"),
                Some(false),
                Some(32768)
            )
        );

        let moe = dir.path().join("moe.gguf");
        write_gguf(&moe, "qwen3moe", "MoE 35B", Some(256), 131072);
        let m = inspect(&moe);
        assert_eq!(
            (m.engine, m.is_moe, m.max_ctx),
            (Some(EngineKind::Llama), Some(true), Some(131072))
        );
    }

    #[test]
    fn gguf_inspect_reads_type_and_embedded_nextn() {
        let dir = tempfile::tempdir().unwrap();
        let write = |path: &Path, kind: &str, tensors: &[&str]| {
            let mut buf = Vec::new();
            buf.extend_from_slice(b"GGUF");
            buf.extend_from_slice(&3u32.to_le_bytes());
            buf.extend_from_slice(&(tensors.len() as u64).to_le_bytes());
            buf.extend_from_slice(&2u64.to_le_bytes());
            push_str(&mut buf, "general.architecture");
            buf.extend_from_slice(&8u32.to_le_bytes());
            push_str(&mut buf, "qwen35");
            push_str(&mut buf, "general.type");
            buf.extend_from_slice(&8u32.to_le_bytes());
            push_str(&mut buf, kind);
            for name in tensors {
                push_str(&mut buf, name);
                buf.extend_from_slice(&2u32.to_le_bytes()); // ndims
                buf.extend_from_slice(&4u64.to_le_bytes());
                buf.extend_from_slice(&4u64.to_le_bytes());
                buf.extend_from_slice(&0u32.to_le_bytes()); // type
                buf.extend_from_slice(&0u64.to_le_bytes()); // offset
            }
            std::fs::write(path, buf).unwrap();
        };
        let mtp = dir.path().join("with-mtp.gguf");
        write(&mtp, "model", &["token_embd.weight", "blk.64.nextn.eh_proj.weight"]);
        let m = inspect(&mtp);
        assert_eq!(m.gguf_type.as_deref(), Some("model"));
        assert!(m.has_embedded_mtp);

        let plain = dir.path().join("plain.gguf");
        write(&plain, "model", &["token_embd.weight"]);
        assert!(!inspect(&plain).has_embedded_mtp);

        let imatrix = dir.path().join("imatrix.gguf");
        write(&imatrix, "imatrix", &[]);
        let i = inspect(&imatrix);
        assert_eq!(i.gguf_type.as_deref(), Some("imatrix"));
        assert!(!i.has_embedded_mtp);
    }

    #[test]
    fn inspects_basalt_header() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("pack.basalt");
        let entries = ["dense", "experts", "vision/mmproj", "hc8"];
        let mut buf = vec![0u8; 64 + entries.len() * 128];
        buf[..8].copy_from_slice(b"BASALTMF");
        buf[8..12].copy_from_slice(&2u32.to_le_bytes());
        buf[12..16].copy_from_slice(&(entries.len() as u32).to_le_bytes());
        for (i, name) in entries.iter().enumerate() {
            let off = 64 + i * 128;
            buf[off..off + name.len()].copy_from_slice(name.as_bytes());
        }
        std::fs::write(&path, buf).unwrap();
        let b = inspect(&path);
        assert_eq!(
            (b.engine, b.is_moe, b.vision, b.needs_ngram),
            (Some(EngineKind::Basalt), Some(true), Some(true), true)
        );
    }

    #[test]
    fn ninfer_json_handles_reordered_keys_and_gguf_caps_nesting() {
        let reordered = br#"{"metadata":{"name":"Alt"},"components":{"dfly2":{},"text":{"config":{"model_type":"x"}}}}"#;
        let (_, v) = find_ninfer_json(reordered).unwrap();
        assert_eq!(v["metadata"]["name"], "Alt");

        // Build deeply nested GGUF array (val_type=9, elem=9, count=1) x 12
        let mut buf = Vec::new();
        for _ in 0..12 {
            buf.extend_from_slice(&9u32.to_le_bytes());
            buf.extend_from_slice(&1u64.to_le_bytes());
        }
        let mut cur = std::io::Cursor::new(buf);
        assert!(skip_gguf_value(&mut cur, 9).is_none());
    }
}

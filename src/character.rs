//! Character card import/export supporting SillyTavern/RisuAI V1, V2 (`chara_card_v2`),
//! and V3 (`chara_card_v3`) JSON and PNG (`tEXt`/`iTXt` `ccv3` and `chara`) formats.
use crate::config::{Config, Personality};
use anyhow::{Context, Result, bail};
use base64::{
    Engine as _,
    engine::general_purpose::{STANDARD, STANDARD_NO_PAD},
};
use serde_json::{Value, json};
use std::path::Path;

const PNG_MAGIC: &[u8; 8] = b"\x89PNG\r\n\x1a\n";
const MAX_FILE: u64 = 16 << 20;
const MAX_CHUNK: usize = 8 << 20;

/// Decode standard base64 with or without padding, ignoring embedded ASCII whitespace.
fn decode_base64(input: &str) -> Result<Vec<u8>> {
    let clean: String = input.chars().filter(|c| !c.is_ascii_whitespace()).collect();
    STANDARD
        .decode(&clean)
        .or_else(|_| STANDARD_NO_PAD.decode(&clean))
        .context("character card metadata is not valid base64")
}

/// Extract embedded character card JSON from PNG `tEXt` or uncompressed `iTXt` chunks.
/// Prefers `ccv3` (V3) over `chara` (V2).
pub fn extract_png_card_json(bytes: &[u8]) -> Result<String> {
    if bytes.len() < PNG_MAGIC.len() || &bytes[..8] != PNG_MAGIC {
        bail!("file is not a valid PNG image");
    }
    let mut pos = 8usize;
    let mut v2: Option<String> = None;
    let mut v3: Option<String> = None;
    while pos + 12 <= bytes.len() {
        let len = u32::from_be_bytes([bytes[pos], bytes[pos + 1], bytes[pos + 2], bytes[pos + 3]])
            as usize;
        if len > MAX_CHUNK {
            bail!("PNG chunk exceeds {} MiB limit", MAX_CHUNK >> 20);
        }
        let kind = &bytes[pos + 4..pos + 8];
        let data_start = pos + 8;
        let data_end = data_start
            .checked_add(len)
            .context("PNG chunk length overflow")?;
        let next = data_end.checked_add(4).context("PNG chunk overflow")?;
        if next > bytes.len() {
            bail!("PNG file is truncated");
        }
        let data = &bytes[data_start..data_end];
        if kind == b"tEXt" {
            if let Some(nul) = data.iter().position(|b| *b == 0) {
                let key = std::str::from_utf8(&data[..nul])
                    .unwrap_or("")
                    .to_ascii_lowercase();
                if matches!(key.as_str(), "chara" | "ccv3") {
                    let val = std::str::from_utf8(&data[nul + 1..])
                        .context("PNG text chunk is not UTF-8")?;
                    let decoded = String::from_utf8(decode_base64(val)?)
                        .context("character card JSON is not UTF-8")?;
                    if key == "ccv3" {
                        v3 = Some(decoded);
                    } else if v2.is_none() {
                        v2 = Some(decoded);
                    }
                }
            }
        } else if kind == b"iTXt"
            && let Some(nul) = data.iter().position(|b| *b == 0)
        {
            let key = std::str::from_utf8(&data[..nul])
                .unwrap_or("")
                .to_ascii_lowercase();
            let rest = &data[nul + 1..];
            // iTXt layout: compression_flag (1), compression_method (1), lang\0, translated\0, text
            if matches!(key.as_str(), "chara" | "ccv3") && rest.len() >= 4 && rest[0] == 0 {
                let after_lang = rest[2..].iter().position(|b| *b == 0).map(|i| 2 + i + 1);
                let text_start = after_lang
                    .and_then(|s| rest[s..].iter().position(|b| *b == 0).map(|i| s + i + 1));
                if let Some(start) = text_start {
                    let val = std::str::from_utf8(&rest[start..])
                        .context("PNG iTXt chunk is not UTF-8")?;
                    let decoded = String::from_utf8(decode_base64(val)?)
                        .context("character card JSON is not UTF-8")?;
                    if key == "ccv3" {
                        v3 = Some(decoded);
                    } else if v2.is_none() {
                        v2 = Some(decoded);
                    }
                }
            }
        } else if kind == b"IEND" {
            break;
        }
        pos = next;
    }
    v3.or(v2)
        .context("PNG does not contain a character card (no ccv3 or chara metadata chunk)")
}

fn str_field(obj: &serde_json::Map<String, Value>, key: &str) -> String {
    obj.get(key)
        .and_then(Value::as_str)
        .map(|s| s.replace("\r\n", "\n").trim().to_string())
        .unwrap_or_default()
}

fn vec_field(obj: &serde_json::Map<String, Value>, key: &str) -> Vec<String> {
    obj.get(key)
        .and_then(Value::as_array)
        .map(|arr| {
            arr.iter()
                .filter_map(Value::as_str)
                .map(|s| s.replace("\r\n", "\n").trim().to_string())
                .filter(|s| !s.is_empty())
                .collect()
        })
        .unwrap_or_default()
}

/// Parse a V1, V2 (`chara_card_v2`), or V3 (`chara_card_v3`) JSON character card into a `Personality`.
pub fn parse_card_json(json_str: &str) -> Result<Personality> {
    let root: Value = serde_json::from_str(json_str).context("character card is not valid JSON")?;
    let obj = match root.get("data").and_then(Value::as_object) {
        Some(data) => data,
        None => root
            .as_object()
            .context("character card JSON must be an object")?,
    };
    let mut p = Personality {
        verbosity: Default::default(),
        prompt: String::new(),
        name: str_field(obj, "name"),
        description: str_field(obj, "description"),
        personality: str_field(obj, "personality"),
        scenario: str_field(obj, "scenario"),
        first_mes: str_field(obj, "first_mes"),
        mes_example: str_field(obj, "mes_example"),
        system_prompt: str_field(obj, "system_prompt"),
        post_history_instructions: str_field(obj, "post_history_instructions"),
        alternate_greetings: vec_field(obj, "alternate_greetings"),
        tags: vec_field(obj, "tags"),
        creator: str_field(obj, "creator"),
        creator_notes: str_field(obj, "creator_notes"),
        character_version: str_field(obj, "character_version"),
    };
    if p.name.is_empty()
        && p.description.is_empty()
        && p.personality.is_empty()
        && p.system_prompt.is_empty()
    {
        bail!("character card has no name, description, personality, or system_prompt");
    }
    // Older cards sometimes put the entire instruction inside `description` with no `system_prompt`.
    if p.prompt.is_empty() && p.description.is_empty() && !p.system_prompt.is_empty() {
        p.prompt = p.system_prompt.clone();
    }
    Ok(p)
}

/// Convert a character name or file stem into a valid Lostra personality slug.
pub fn slugify(raw: &str) -> String {
    let mut slug = String::new();
    let mut prev_dash = true;
    for c in raw.chars() {
        if c.is_ascii_alphanumeric() {
            slug.push(c.to_ascii_lowercase());
            prev_dash = false;
        } else if !prev_dash {
            slug.push('-');
            prev_dash = true;
        }
    }
    let slug = slug.trim_matches('-').chars().take(48).collect::<String>();
    let slug = slug.trim_matches('-').to_string();
    if slug.is_empty() || Config::RESERVED_PERSONALITY.contains(&slug.as_str()) {
        if slug.is_empty() {
            "character".into()
        } else {
            format!("{slug}-card")
        }
    } else {
        slug
    }
}

/// Import a character card (`.png`, `.json`) or Lostra personality (`.toml`).
/// Returns `(suggested_slug, Personality)`.
pub fn import_file(path: &Path) -> Result<(String, Personality)> {
    let meta =
        std::fs::metadata(path).with_context(|| format!("cannot open {}", path.display()))?;
    if !meta.is_file() {
        bail!("{} is not a regular file", path.display());
    }
    if meta.len() > MAX_FILE {
        bail!("{} is larger than {} MiB", path.display(), MAX_FILE >> 20);
    }
    let bytes = std::fs::read(path)?;
    let ext = path
        .extension()
        .and_then(|e| e.to_str())
        .unwrap_or("")
        .to_ascii_lowercase();
    let p = if bytes.starts_with(PNG_MAGIC) {
        let json = extract_png_card_json(&bytes)?;
        parse_card_json(&json)?
    } else if ext == "toml" {
        let text = std::str::from_utf8(&bytes).context("personality TOML is not UTF-8")?;
        toml::from_str::<Personality>(text).with_context(|| format!("parse {}", path.display()))?
    } else {
        let text = std::str::from_utf8(&bytes).context("character card is not UTF-8")?;
        let trimmed = text.trim_start();
        if ext == "json" || trimmed.starts_with('{') {
            parse_card_json(trimmed)?
        } else {
            bail!("unsupported character card format; use .png, .json, or .toml");
        }
    };
    let stem = path
        .file_stem()
        .and_then(|s| s.to_str())
        .unwrap_or("character");
    let slug = slugify(if p.name.is_empty() { stem } else { &p.name });
    Ok((slug, p))
}

/// Export a Lostra `Personality` as a pretty-printed `chara_card_v2` JSON string.
pub fn export_card_v2_json(slug: &str, p: &Personality) -> Result<String> {
    let name = p.display_name(slug);
    let description = if p.description.is_empty() {
        p.prompt.clone()
    } else {
        p.description.clone()
    };
    let system_prompt = if p.system_prompt.is_empty() && !p.description.is_empty() {
        p.prompt.clone()
    } else {
        p.system_prompt.clone()
    };
    let card = json!({
        "spec": "chara_card_v2",
        "spec_version": "2.0",
        "data": {
            "name": name,
            "description": description,
            "personality": p.personality,
            "scenario": p.scenario,
            "first_mes": p.first_mes,
            "mes_example": p.mes_example,
            "creator_notes": p.creator_notes,
            "system_prompt": system_prompt,
            "post_history_instructions": p.post_history_instructions,
            "alternate_greetings": p.alternate_greetings,
            "tags": p.tags,
            "creator": p.creator,
            "character_version": p.character_version,
            "extensions": {
                "lostra": {
                    "verbosity": p.verbosity.name(),
                    "prompt": p.prompt,
                }
            }
        }
    });
    Ok(serde_json::to_string_pretty(&card)? + "\n")
}

#[cfg(test)]
mod tests {
    use super::*;

    fn png_with_chunks(chunks: &[(&[u8; 4], &[u8])]) -> Vec<u8> {
        let mut out = PNG_MAGIC.to_vec();
        for (kind, data) in chunks {
            out.extend_from_slice(&(data.len() as u32).to_be_bytes());
            out.extend_from_slice(*kind);
            out.extend_from_slice(data);
            out.extend_from_slice(&0u32.to_be_bytes()); // dummy CRC (reader does not verify CRC)
        }
        out.extend_from_slice(&0u32.to_be_bytes());
        out.extend_from_slice(b"IEND");
        out.extend_from_slice(&0u32.to_be_bytes());
        out
    }

    #[test]
    fn parses_v1_v2_and_v3_json_cards() {
        let v1 = r#"{"name":"Ada","description":"Mathematician","personality":"Sharp","scenario":"Lab","first_mes":"Hi {{user}}","mes_example":"<START>"}"#;
        let p1 = parse_card_json(v1).unwrap();
        assert_eq!(
            (
                p1.name.as_str(),
                p1.description.as_str(),
                p1.personality.as_str()
            ),
            ("Ada", "Mathematician", "Sharp")
        );

        let v2 = r#"{"spec":"chara_card_v2","spec_version":"2.0","data":{"name":"Grace","description":"Admiral","tags":["history","compiler"],"alternate_greetings":["Ahoy","Hello"],"creator":"Navy","character_version":"2.1","post_history_instructions":"Stay crisp."}}"#;
        let p2 = parse_card_json(v2).unwrap();
        assert_eq!(p2.name, "Grace");
        assert_eq!(p2.tags, ["history", "compiler"]);
        assert_eq!(p2.alternate_greetings, ["Ahoy", "Hello"]);
        assert_eq!(p2.post_history_instructions, "Stay crisp.");

        let v3 = r#"{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"Lin","description":"Engineer","system_prompt":"Be exact."}}"#;
        let p3 = parse_card_json(v3).unwrap();
        assert_eq!(
            (p3.name.as_str(), p3.system_prompt.as_str()),
            ("Lin", "Be exact.")
        );

        assert!(parse_card_json("{}").is_err());
        assert!(parse_card_json("not json").is_err());
    }

    #[test]
    fn png_extracts_text_and_itxt_and_prefers_ccv3() {
        let v2 = STANDARD.encode(r#"{"spec":"chara_card_v2","spec_version":"2.0","data":{"name":"OldV2","description":"v2 desc"}}"#);
        let v3 = STANDARD_NO_PAD.encode(r#"{"spec":"chara_card_v3","spec_version":"3.0","data":{"name":"NewV3","description":"v3 desc"}}"#);

        let mut text_v2 = b"chara\0".to_vec();
        text_v2.extend_from_slice(v2.as_bytes());
        let mut text_v3 = b"ccv3\0".to_vec();
        text_v3.extend_from_slice(v3.as_bytes());

        let both = png_with_chunks(&[(b"tEXt", &text_v2), (b"tEXt", &text_v3)]);
        let p = parse_card_json(&extract_png_card_json(&both).unwrap()).unwrap();
        assert_eq!(p.name, "NewV3", "ccv3 must take precedence over chara");

        let mut itxt_v2 = b"chara\0\x00\x00en\0\0".to_vec();
        itxt_v2.extend_from_slice(v2.as_bytes());
        let only_itxt = png_with_chunks(&[(b"iTXt", &itxt_v2)]);
        let p_itxt = parse_card_json(&extract_png_card_json(&only_itxt).unwrap()).unwrap();
        assert_eq!(p_itxt.name, "OldV2");

        assert!(extract_png_card_json(b"not a png").is_err());
        assert!(extract_png_card_json(&png_with_chunks(&[])).is_err());
    }

    #[test]
    fn export_v2_round_trips_and_slugify_avoids_reserved() {
        let p = Personality {
            name: "Captain Nemo!".into(),
            description: "Commands the Nautilus.".into(),
            personality: "Brooding, brilliant.".into(),
            scenario: "Below the Pacific.".into(),
            tags: vec!["sci-fi".into()],
            prompt: "Keep answers nautical.".into(),
            ..Default::default()
        };
        let json = export_card_v2_json("nemo", &p).unwrap();
        let back = parse_card_json(&json).unwrap();
        assert_eq!(back.name, "Captain Nemo!");
        assert_eq!(back.description, "Commands the Nautilus.");
        assert_eq!(back.system_prompt, "Keep answers nautical.");
        assert_eq!(back.tags, ["sci-fi"]);

        assert_eq!(slugify("Captain Nemo!"), "captain-nemo");
        assert_eq!(slugify("edit"), "edit-card");
        assert_eq!(slugify("!!!"), "character");
    }
}

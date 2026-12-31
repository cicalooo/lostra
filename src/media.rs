//! Turns images, PDFs, videos and text files into message parts.
use crate::config::{Config, expand, private_dir};
use crate::context::{image_tokens, rough_tokens};
use crate::store::{Part, Store};
use anyhow::{Context, Result, bail};
use std::io::Cursor;
use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::Mutex;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::process::Command;

pub struct Target<'a> {
    pub cfg: &'a Config,
    pub runtime: &'a Path,
    pub store: &'a Mutex<Store>,
    pub session: &'a str,
    pub budget_px: u32,
    pub vision: bool,
    pub max_frames: usize,
}

async fn run(program: &str, args: &[&str], stdin: Option<&[u8]>) -> Result<Vec<u8>> {
    let mut child = Command::new(program)
        .args(args)
        .stdin(if stdin.is_some() { Stdio::piped() } else { Stdio::null() })
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true)
        .process_group(0)
        .spawn()
        .with_context(|| format!("{program} is not installed"))?;
    let group = crate::engine::Group::of(&child);
    let mut pipe = stdin.map(|_| child.stdin.take().expect("piped"));
    let mut stdout = child.stdout.take().expect("piped");
    let mut stderr = child.stderr.take().expect("piped");
    let (mut out, mut err) = (Vec::new(), Vec::new());
    let feed = async {
        if let (Some(mut p), Some(data)) = (pipe.take(), stdin) {
            let _ = p.write_all(data).await;
            let _ = p.shutdown().await;
            drop(p);
        }
    };
    let (_, a, b) = tokio::join!(feed, stdout.read_to_end(&mut out), stderr.read_to_end(&mut err));
    a.and(b)?;
    let status = child.wait().await?;
    group.forget();
    if !status.success() {
        bail!("{program}: {}", String::from_utf8_lossy(&err).lines().last().unwrap_or("failed"));
    }
    Ok(out)
}

fn shrink(data: &[u8], budget_px: u32) -> Result<(Vec<u8>, u32, u32)> {
    let img = image::load_from_memory(data)?;
    let (w, h) = (img.width(), img.height());
    let scale = (f64::from(budget_px) / (f64::from(w) * f64::from(h))).sqrt();
    let img = if scale < 1.0 {
        let side = |n: u32| ((f64::from(n) * scale) as u32).max(1);
        img.resize_exact(side(w), side(h), image::imageops::FilterType::CatmullRom)
    } else {
        img
    };
    let mut out = Vec::new();
    img.to_rgb8().write_to(&mut Cursor::new(&mut out), image::ImageFormat::Png)?;
    Ok((out, img.width(), img.height()))
}

/// Decode, shrink to the pixel budget and re-encode. This also drops EXIF and other metadata.
pub async fn normalize(data: &[u8], budget_px: u32) -> Result<(Vec<u8>, u32, u32)> {
    let owned = data.to_vec();
    if let Ok(res) = tokio::task::spawn_blocking(move || shrink(&owned, budget_px)).await? {
        return Ok(res);
    }
    // HEIC, SVG and other formats the image crate cannot read.
    let png = run("magick", &["-", "png:-"], Some(data)).await.context("unsupported image format")?;
    tokio::task::spawn_blocking(move || shrink(&png, budget_px)).await?
}

pub async fn image_part(t: &Target<'_>, name: &str, data: &[u8], full: bool) -> Result<Part> {
    if !t.vision {
        bail!("this profile has no vision; pick another with /model");
    }
    let (png, w, h) = normalize(data, if full { 16_000_000 } else { t.budget_px }).await?;
    let blob = t.store.lock().unwrap().put_blob(t.session, "image", name, &png)?;
    Ok(Part::Image { blob, name: name.into(), w, h })
}

/// "1-3,7" as page numbers, at most `count`.
pub fn pages(spec: &str, count: usize) -> Result<Vec<usize>> {
    let mut out = Vec::new();
    for piece in spec.split(',').map(str::trim).filter(|p| !p.is_empty()) {
        let (a, b) = piece.split_once('-').unwrap_or((piece, piece));
        let (a, b): (usize, usize) = (a.trim().parse().context("bad page range")?, b.trim().parse().context("bad page range")?);
        if a == 0 || a > b || a > count {
            bail!("page range {piece} is outside 1-{count}");
        }
        out.extend(a..=b.min(count));
    }
    out.sort_unstable();
    out.dedup();
    Ok(out)
}

async fn pdf_text(path: &str, range: Option<(usize, usize)>) -> Result<Vec<String>> {
    let (first, last);
    let mut args = vec!["-layout"];
    if let Some((f, l)) = range {
        first = f.to_string();
        last = l.to_string();
        args.extend(["-f", &first, "-l", &last]);
    }
    args.extend(["--", path, "-"]);
    let text = String::from_utf8_lossy(&run("pdftotext", &args, None).await?).into_owned();
    let mut pages: Vec<String> = text.split('\u{c}').map(str::to_string).collect();
    pages.pop(); // pdftotext ends every page with a form feed
    Ok(pages)
}

pub async fn pdf_count(path: &Path) -> Result<usize> {
    let file = path.display().to_string();
    if let Ok(out) = run("pdfinfo", &["--", &file], None).await
        && let Some(n) = String::from_utf8_lossy(&out)
            .lines()
            .find_map(|l| l.strip_prefix("Pages:")?.trim().parse::<usize>().ok())
    {
        return Ok(n);
    }
    Ok(pdf_text(&file, None).await?.len())
}

pub async fn pdf_parts(t: &Target<'_>, path: &Path, spec: &str) -> Result<Vec<Part>> {
    let file = path.display().to_string();
    let name = file_name(path);
    let total = pdf_count(path).await?;
    let wanted = if spec.is_empty() { (1..=total).collect() } else { pages(spec, total)? };
    let Some((&first, &last)) = wanted.first().zip(wanted.last()) else { return Ok(vec![]) };
    let text = pdf_text(&file, Some((first, last))).await?;
    let mut parts = Vec::new();
    let mut rendered = 0;
    for n in wanted {
        let body = text.get(n - first).map_or("", String::as_str).trim();
        if body.chars().filter(|c| c.is_alphanumeric()).count() >= 20 {
            parts.push(Part::Document { name: format!("{name} page {n}"), text: body.into() });
        } else if t.vision && rendered < 20 {
            let page = n.to_string();
            let png = run("pdftoppm", &["-png", "-r", "130", "-f", &page, "-l", &page, "--", &file], None).await?;
            parts.push(Part::Text { text: format!("[{name} page {n}]") });
            parts.push(image_part(t, &format!("{name} page {n}"), &png, false).await?);
            rendered += 1;
        } else {
            parts.push(Part::Text { text: format!("[{name} page {n} has no text layer and was not rendered]") });
        }
    }
    Ok(parts)
}

pub fn clock(secs: f64) -> String {
    let s = secs as u64;
    format!("{:02}:{:02}:{:02}", s / 3600, s / 60 % 60, s % 60)
}

/// Scene changes when there are enough of them, otherwise evenly spaced frames; never more than `budget`.
pub fn pick_times(scenes: &[f64], duration: f64, budget: usize) -> Vec<f64> {
    let budget = budget.max(1);
    if scenes.len() >= 4 && scenes.len() < budget {
        return std::iter::once(0.0).chain(scenes.iter().copied()).collect();
    }
    if scenes.len() >= budget {
        return (0..budget).map(|i| scenes[i * scenes.len() / budget]).collect();
    }
    // At most 2 frames per second, the model card's own default.
    let n = budget.min(((duration * 2.0) as usize).max(1));
    (0..n).map(|i| duration * (i as f64 + 0.5) / n as f64).collect()
}

pub async fn video_parts(t: &Target<'_>, path: &Path, range: Option<(f64, f64)>) -> Result<Vec<Part>> {
    if !t.vision {
        bail!("this profile has no vision; pick another with /model");
    }
    let file = path.canonicalize()?.display().to_string();
    let probe = run("ffprobe", &["-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", &file], None).await?;
    let total: f64 = String::from_utf8_lossy(&probe).trim().parse().context("the video has no length")?;
    let (from, to) = range.unwrap_or((0.0, total));
    let (from, to) = (from.clamp(0.0, total), to.clamp(0.0, total));
    if from >= to {
        bail!("the time range is outside the video ({} long)", clock(total));
    }
    let dir = t.runtime.join("frames").join(crate::store::new_id());
    private_dir(&dir)?;
    let _clean = Cleanup(dir.clone());
    let (start, length) = (from.to_string(), (to - from).to_string());
    let list = dir.join("scenes.txt").display().to_string();
    let filter = format!("select='gt(scene,0.3)',metadata=print:file={list}");
    run("ffmpeg", &["-v", "error", "-nostdin", "-ss", &start, "-t", &length, "-i", &file, "-an", "-vf", &filter, "-f", "null", "-"], None).await?;
    let scenes: Vec<f64> = std::fs::read_to_string(&list)
        .unwrap_or_default()
        .lines()
        .filter_map(|l| l.split_once("pts_time:")?.1.split_whitespace().next()?.parse().ok())
        .collect();
    let budget = t.max_frames.min(t.cfg.media.max_frames);
    let mut parts = vec![Part::Text { text: format!("[video {}, {} long]", file_name(path), clock(total)) }];
    for at in pick_times(&scenes, to - from, budget) {
        let at = from + at;
        let png = run(
            "ffmpeg",
            &["-v", "error", "-nostdin", "-ss", &at.to_string(), "-i", &file, "-frames:v", "1", "-f", "image2pipe", "-c:v", "png", "-"],
            None,
        )
        .await?;
        if !png.is_empty() {
            parts.push(Part::Text { text: format!("[{}]", clock(at)) });
            parts.push(image_part(t, &format!("{} {}", file_name(path), clock(at)), &png, false).await?);
        }
    }
    if !t.cfg.media.whisper_model.is_empty() {
        let wav = dir.join("audio.wav").display().to_string();
        let heard = match run("ffmpeg", &["-v", "error", "-nostdin", "-ss", &start, "-t", &length, "-i", &file, "-vn", "-ar", "16000", "-ac", "1", &wav], None).await {
            Ok(_) => run("whisper-cli", &["-np", "-m", &expand(&t.cfg.media.whisper_model).display().to_string(), "-f", &wav], None).await,
            Err(e) => Err(e),
        };
        let text = heard.map_or_else(|e| format!("no transcript: {e:#}"), |b| String::from_utf8_lossy(&b).trim().to_string());
        parts.push(Part::Document { name: format!("{} audio transcript", file_name(path)), text });
    }
    Ok(parts)
}

struct Cleanup(PathBuf);
impl Drop for Cleanup {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

pub fn file_name(path: &Path) -> String {
    path.file_name().map_or_else(|| "file".into(), |n| n.to_string_lossy().into_owned())
}

pub fn kind(path: &Path) -> &'static str {
    match path.extension().and_then(|e| e.to_str()).unwrap_or("").to_lowercase().as_str() {
        "png" | "jpg" | "jpeg" | "webp" | "gif" | "bmp" | "heic" | "heif" | "avif" | "svg" => "image",
        "pdf" => "pdf",
        "mp4" | "mkv" | "webm" | "mov" | "avi" | "m4v" => "video",
        _ => "text",
    }
}

pub async fn file_parts(t: &Target<'_>, path: &Path, pages: &str, full: bool) -> Result<Vec<Part>> {
    let meta = tokio::fs::metadata(path).await.with_context(|| format!("open {}", path.display()))?;
    if !meta.is_file() {
        bail!("{} is not a regular file", path.display());
    }
    let size = meta.len();
    match kind(path) {
        "image" if size > 100 << 20 => bail!("the image is larger than 100 MiB"),
        "image" => Ok(vec![image_part(t, &file_name(path), &tokio::fs::read(path).await?, full).await?]),
        "pdf" => pdf_parts(t, path, pages).await,
        "video" => video_parts(t, path, None).await,
        _ if size > 4 << 20 => bail!("text files are limited to 4 MiB"),
        _ => {
            let text = String::from_utf8(tokio::fs::read(path).await?).ok().filter(|t| !t.contains('\0'));
            let text = text.with_context(|| format!("{} is not text, an image, a PDF or a video", file_name(path)))?;
            Ok(vec![Part::Document { name: path.display().to_string(), text }])
        }
    }
}

pub fn parts_tokens(parts: &[Part]) -> usize {
    parts
        .iter()
        .map(|p| match p {
            Part::Image { w, h, .. } => image_tokens(*w, *h),
            Part::Text { text } | Part::Document { text, .. } => rough_tokens(text),
            _ => 0,
        })
        .sum()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn images_shrink_to_the_budget() {
        let mut png = Vec::new();
        image::RgbImage::new(2000, 1000).write_to(&mut Cursor::new(&mut png), image::ImageFormat::Png).unwrap();
        let (_, w, h) = normalize(&png, 500_000).await.unwrap();
        assert_eq!((w, h), (1000, 500));
        assert_eq!(normalize(&png, 9_000_000).await.unwrap().1, 2000);
    }

    #[tokio::test]
    async fn cancelling_media_command_stops_it_promptly() {
        let marker = format!("lostra-media-cancel-test-{}", crate::store::new_id());
        let res = tokio::time::timeout(
            std::time::Duration::from_millis(100),
            run("sh", &["-c", &format!("exec -a {marker} sleep 30")], None),
        )
        .await;
        assert!(res.is_err());
        tokio::time::sleep(std::time::Duration::from_millis(100)).await;
        let out = std::process::Command::new("pgrep").args(["-f", &marker]).output().unwrap();
        assert!(out.stdout.is_empty(), "child process lingered after cancellation");
    }

    #[test]
    fn page_ranges() {
        assert_eq!(pages("1-3, 7,2", 10).unwrap(), [1, 2, 3, 7]);
        assert_eq!(pages("8-99", 10).unwrap(), [8, 9, 10]);
        assert!(pages("0", 10).is_err() && pages("11", 10).is_err() && pages("5-2", 10).is_err() && pages("x", 10).is_err());
    }

    #[test]
    fn frame_times_respect_the_budget() {
        assert_eq!(pick_times(&[], 10.0, 4), [1.25, 3.75, 6.25, 8.75]);
        assert_eq!(pick_times(&[], 0.2, 64).len(), 1);
        assert_eq!(pick_times(&[1.0, 2.0, 3.0, 4.0], 9.0, 64), [0.0, 1.0, 2.0, 3.0, 4.0]);
        let many: Vec<f64> = (0..500).map(f64::from).collect();
        assert_eq!(pick_times(&many, 500.0, 64).len(), 64);
        assert_eq!(clock(3723.9), "01:02:03");
    }
}

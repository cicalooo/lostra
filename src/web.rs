//! Search through a local SearXNG and scraping through Firecrawl Local, with a plain HTTP fallback.
use crate::config::{Config, expand};
use anyhow::{Context, Result, bail};
use serde_json::{Value, json};
use std::net::IpAddr;
use std::time::Duration;

const MAX_PAGE: usize = 8 * 1024 * 1024;

fn public(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => {
            let [a, b, ..] = v4.octets();
            !(v4.is_private() || v4.is_loopback() || v4.is_link_local() || v4.is_unspecified() || v4.is_multicast() || v4.is_broadcast())
                && !(a == 100 && (64..128).contains(&b))
                && a != 0
        }
        IpAddr::V6(v6) => match v6.to_ipv4() {
            Some(v4) => public(v4.into()),
            None => !(v6.is_loopback() || v6.is_unspecified() || v6.is_multicast() || v6.is_unique_local() || v6.is_unicast_link_local()),
        },
    }
}

/// Parse a URL and resolve it, refusing anything on this machine or the local network.
/// The model picks these URLs, so a page it read could otherwise point it at a router or a local service.
async fn check_url(url: &str) -> Result<(reqwest::Url, Vec<std::net::SocketAddr>)> {
    let url = reqwest::Url::parse(url).context("not a full URL")?;
    if !matches!(url.scheme(), "http" | "https") {
        bail!("only http and https URLs work");
    }
    let host = url.host_str().context("the URL has no host")?.trim_matches(['[', ']']).to_string();
    let port = url.port_or_known_default().unwrap_or(443);
    let addrs: Vec<_> = tokio::net::lookup_host((host.as_str(), port)).await.with_context(|| format!("cannot resolve {host}"))?.collect();
    if addrs.is_empty() || addrs.iter().any(|a| !public(a.ip())) {
        bail!("{host} is on the local machine or network; web tools only reach the public internet");
    }
    Ok((url, addrs))
}

fn local_client() -> Result<reqwest::Client> {
    Ok(reqwest::Client::builder().no_proxy().connect_timeout(Duration::from_secs(5)).timeout(Duration::from_secs(90)).build()?)
}

pub async fn search(cfg: &Config, query: &str, page: u64) -> Result<String> {
    let mut url = reqwest::Url::parse(&cfg.web.searxng_url)?.join("/search")?;
    url.query_pairs_mut().append_pair("q", query).append_pair("format", "json").append_pair("pageno", &page.max(1).to_string());
    let response = local_client()?.get(url).send().await.context("SearXNG is not running (systemctl --user start lostra-searxng)")?;
    if response.status() == 403 {
        bail!("SearXNG refused JSON output; add `json` to search.formats in its settings.yml");
    }
    let v: Value = response.error_for_status()?.json().await?;
    let mut out = String::new();
    for (i, r) in v["results"].as_array().into_iter().flatten().take(10).enumerate() {
        let field = |k: &str| r[k].as_str().unwrap_or("").trim().to_string();
        out.push_str(&format!("{}. {}\n{}\n{}\n\n", i + 1, field("title"), field("url"), crate::context::clip(&field("content"), 500)));
    }
    if out.is_empty() {
        let broken = v["unresponsive_engines"].as_array().map_or(0, Vec::len);
        bail!("no results ({broken} search engines did not answer)");
    }
    Ok(out)
}

async fn firecrawl(cfg: &Config, method: reqwest::Method, path: &str, body: Option<Value>) -> Result<Value> {
    let mut request = local_client()?.request(method, format!("{}{path}", cfg.web.firecrawl_url.trim_end_matches('/')));
    if !cfg.web.firecrawl_key_file.is_empty() {
        let key = std::fs::read_to_string(expand(&cfg.web.firecrawl_key_file)).context("read web.firecrawl_key_file")?;
        // Accept a bare token or a KEY=value env file.
        let key = key.lines().find(|l| !l.trim().is_empty() && !l.starts_with('#')).unwrap_or("").trim();
        request = request.bearer_auth(key.rsplit_once('=').map_or(key, |k| k.1).trim_matches(['"', '\'']));
    }
    if let Some(body) = body {
        request = request.json(&body);
    }
    let v: Value = request.send().await.context("Firecrawl is not reachable")?.error_for_status()?.json().await?;
    if v["success"] == json!(false) {
        bail!("Firecrawl: {}", v["error"].as_str().unwrap_or("failed"));
    }
    Ok(v)
}

pub async fn fetch(cfg: &Config, url: &str) -> Result<String> {
    let (checked, _) = check_url(url).await?;
    let body = json!({"url": checked.as_str(), "formats": ["markdown"], "onlyMainContent": true});
    match firecrawl(cfg, reqwest::Method::POST, "/v2/scrape", Some(body)).await {
        Ok(v) => {
            if let Some(md) = v["data"]["markdown"].as_str().filter(|m| !m.trim().is_empty()) {
                let title = v["data"]["metadata"]["title"].as_str().unwrap_or("");
                return Ok(format!("# {title}\n{checked}\n\n{md}"));
            }
            plain_fetch(url).await
        }
        Err(scrape) => plain_fetch(url).await.with_context(|| format!("Firecrawl also failed: {scrape:#}")),
    }
}

async fn plain_fetch(start: &str) -> Result<String> {
    let mut next = start.to_string();
    for _ in 0..6 {
        let (url, addrs) = check_url(&next).await?;
        // Pin the checked addresses, so the name cannot resolve to something else for the request itself.
        let client = reqwest::Client::builder()
            .redirect(reqwest::redirect::Policy::none())
            .resolve_to_addrs(url.host_str().unwrap_or(""), &addrs)
            .user_agent("Mozilla/5.0 (X11; Linux x86_64)")
            .timeout(Duration::from_secs(30))
            .build()?;
        let mut response = client.get(url.clone()).send().await?;
        if response.status().is_redirection() {
            let to = response.headers().get("location").and_then(|l| l.to_str().ok()).context("redirect without a target")?;
            next = url.join(to)?.to_string();
            continue;
        }
        let status = response.status();
        if !status.is_success() {
            bail!("{url} answered {status}");
        }
        let kind = response.headers().get("content-type").and_then(|c| c.to_str().ok()).unwrap_or("text/html").to_string();
        if !["text/", "json", "xml"].iter().any(|k| kind.contains(k)) {
            bail!("{url} is {kind}, not a page");
        }
        let mut bytes = Vec::new();
        while let Some(chunk) = response.chunk().await? {
            bytes.extend_from_slice(&chunk);
            if bytes.len() > MAX_PAGE {
                bail!("{url} is larger than 8 MiB");
            }
        }
        let text = if kind.contains("html") { html2text::from_read(&bytes[..], 120)? } else { String::from_utf8_lossy(&bytes).into() };
        return Ok(format!("{url}\n\n{text}"));
    }
    bail!("too many redirects")
}

pub async fn map(cfg: &Config, url: &str, limit: u64) -> Result<String> {
    let (url, _) = check_url(url).await?;
    let v = firecrawl(cfg, reqwest::Method::POST, "/v2/map", Some(json!({"url": url.as_str(), "limit": limit.clamp(1, 500)}))).await?;
    let links = v["links"].as_array().context("Firecrawl sent no links")?;
    Ok(links.iter().filter_map(|l| l["url"].as_str().or(l.as_str())).collect::<Vec<_>>().join("\n"))
}

pub async fn crawl(cfg: &Config, url: &str, limit: u64, depth: u64) -> Result<String> {
    let (url, _) = check_url(url).await?;
    let body = json!({"url": url.as_str(), "limit": limit.clamp(1, 25), "maxDiscoveryDepth": depth.clamp(1, 3),
        "scrapeOptions": {"formats": ["markdown"], "onlyMainContent": true}});
    let id = firecrawl(cfg, reqwest::Method::POST, "/v2/crawl", Some(body)).await?["id"].as_str().context("no crawl id")?.to_string();
    loop {
        tokio::time::sleep(Duration::from_secs(1)).await;
        let v = firecrawl(cfg, reqwest::Method::GET, &format!("/v2/crawl/{id}"), None).await?;
        match v["status"].as_str() {
            Some("completed") => {
                let pages = v["data"].as_array().cloned().unwrap_or_default();
                return Ok(pages
                    .iter()
                    .map(|p| format!("# {}\n{}\n", p["metadata"]["sourceURL"].as_str().unwrap_or("page"), p["markdown"].as_str().unwrap_or("")))
                    .collect());
            }
            Some("failed" | "cancelled") => bail!("the crawl failed"),
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn local_addresses_are_refused() {
        for url in ["http://127.0.0.1/", "http://172.16.0.1:3002/", "http://[::1]/", "http://[::ffff:10.0.0.1]/", "http://169.254.169.254/", "http://0.0.0.0/", "file:///etc/passwd", "nonsense"] {
            assert!(check_url(url).await.is_err(), "{url}");
        }
        assert!(check_url("http://1.1.1.1/").await.is_ok());
    }
}

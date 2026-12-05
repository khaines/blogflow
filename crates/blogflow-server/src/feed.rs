//! Feed and sitemap handlers (port of `internal/server/handlers/feed.go`
//! and `sitemap.go`), with the same HTTP caching semantics as
//! `writeXMLCached`.

use blogflow_content::Post;

use crate::handlers::Rendered;

/// Formats a timestamp RFC 3339 (Go `time.RFC3339`).
pub fn fmt_rfc3339(t: &chrono::DateTime<chrono::Utc>) -> String {
    t.to_rfc3339()
}

/// Formats a timestamp RFC 1123Z (Go `time.RFC1123Z`).
pub fn fmt_rfc1123z(t: &chrono::DateTime<chrono::Utc>) -> String {
    t.format("%a, %d %b %Y %H:%M:%S +0000").to_string()
}

/// XML-escapes text for element content.
pub fn xml_escape(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for c in s.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&apos;"),
            _ => out.push(c),
        }
    }
    out
}

/// Serialises `body` with the XML caching headers (Go `writeXMLCached`):
/// Content-Type, Cache-Control, ETag (first 8 bytes of sha256), and
/// conditional If-None-Match / If-Modified-Since handling.
pub fn write_xml_cached(
    content_type: &str,
    body: &[u8],
    last_mod: Option<&chrono::DateTime<chrono::Utc>>,
    if_none_match: Option<&str>,
    if_modified_since: Option<&str>,
) -> Rendered {
    use sha2::{Digest, Sha256};
    let mut hasher = Sha256::new();
    hasher.update(body);
    let digest = hasher.finalize();
    let etag = format!("\"{}\"", hex::encode(&digest[..8]));

    let mut headers = vec![
        ("Content-Type".to_string(), content_type.to_string()),
        (
            "Cache-Control".to_string(),
            "public, max-age=3600".to_string(),
        ),
        ("ETag".to_string(), etag.clone()),
    ];
    if let Some(lm) = last_mod {
        headers.push((
            "Last-Modified".to_string(),
            lm.format("%a, %d %b %Y %H:%M:%S GMT").to_string(),
        ));
    }

    // If-None-Match takes precedence (RFC 7232 §3.2).
    if let Some(inm) = if_none_match {
        if etag_matches(inm, &etag) {
            return Rendered {
                status: 304,
                headers,
                body: Vec::new(),
            };
        }
        // ETag did not match — serve fresh; skip If-Modified-Since.
        return Rendered {
            status: 200,
            headers,
            body: body.to_vec(),
        };
    }
    if let (Some(lm), Some(ims)) = (last_mod, if_modified_since) {
        if let Ok(t) = http_date_parse(ims) {
            if lm.with_timezone(&chrono::Utc) >= t {
                return Rendered {
                    status: 304,
                    headers,
                    body: Vec::new(),
                };
            }
        }
    }

    Rendered {
        status: 200,
        headers,
        body: body.to_vec(),
    }
}

/// Reports whether the If-None-Match value matches the ETag (wildcard and
/// comma-separated lists, weak-prefix stripped).
pub fn etag_matches(inm_header: &str, etag: &str) -> bool {
    if inm_header.trim() == "*" {
        return true;
    }
    inm_header.split(',').any(|field| {
        let field = field.trim();
        let field = field.strip_prefix("W/").unwrap_or(field);
        field == etag
    })
}

/// Parses an HTTP-date (RFC 1123 format used by If-Modified-Since).
fn http_date_parse(s: &str) -> Result<chrono::DateTime<chrono::Utc>, String> {
    // Try the common forms: "Mon, 02 Jan 2006 15:04:05 GMT" and RFC3339.
    if let Ok(t) = chrono::DateTime::parse_from_rfc3339(s) {
        return Ok(t.with_timezone(&chrono::Utc));
    }
    for fmt in [
        "%a, %d %b %Y %H:%M:%S GMT",
        "%a, %d %b %Y %H:%M:%S %z",
        "%A, %d-%b-%y %H:%M:%S GMT",
    ] {
        if let Ok(naive) = chrono::NaiveDateTime::parse_from_str(s, fmt) {
            return Ok(chrono::DateTime::<chrono::Utc>::from_naive_utc_and_offset(
                naive,
                chrono::Utc,
            ));
        }
    }
    Err(format!("invalid HTTP-date: {s}"))
}

/// Builds the Atom or RSS 2.0 feed body (Go `FeedHandler`).
pub fn build_feed(cfg: &blogflow_config::Config, posts: &[Post]) -> (String, Vec<u8>) {
    let limit = if cfg.feed.items <= 0 {
        20
    } else {
        cfg.feed.items as usize
    };
    let posts: Vec<&Post> = posts.iter().take(limit).collect();

    if cfg.feed.type_ == "rss" {
        let mut pub_date = String::new();
        if let Some(first) = posts.first() {
            if let Some(d) = first.front_matter.date {
                pub_date = fmt_rfc1123z(&d.with_timezone(&chrono::Utc));
            }
        }
        let mut items = String::new();
        for p in &posts {
            let link = format!("{}/posts/{}", cfg.site.base_url, p.slug);
            let pd = p
                .front_matter
                .date
                .map(|d| fmt_rfc1123z(&d.with_timezone(&chrono::Utc)))
                .unwrap_or_default();
            items.push_str(&format!(
                "    <item>\n      <title>{}</title>\n      <link>{}</link>\n      \
                 <description>{}</description>\n      <pubDate>{}</pubDate>\n      \
                 <guid>{}</guid>\n    </item>\n",
                xml_escape(&p.front_matter.title),
                xml_escape(&link),
                xml_escape(&p.summary),
                xml_escape(&pd),
                xml_escape(&link),
            ));
        }
        let lang = if cfg.site.language.is_empty() {
            String::new()
        } else {
            format!(
                "      <language>{}</language>\n",
                xml_escape(&cfg.site.language)
            )
        };
        let body = format!(
            "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<rss version=\"2.0\">\n  <channel>\n    \
             <title>{}</title>\n    <link>{}</link>\n    <description>{}</description>\n{}    <pubDate>{}</pubDate>\n{}</channel>\n</rss>\n",
            xml_escape(&cfg.site.title),
            xml_escape(&cfg.site.base_url),
            xml_escape(&cfg.site.description),
            lang,
            xml_escape(&pub_date),
            items,
        );
        (
            "application/rss+xml; charset=utf-8".into(),
            body.into_bytes(),
        )
    } else {
        let mut updated = chrono::Utc::now().to_rfc3339();
        if let Some(first) = posts.first() {
            if let Some(d) = first.front_matter.date {
                updated = fmt_rfc3339(&d.with_timezone(&chrono::Utc));
            }
        }
        let mut entries = String::new();
        for p in &posts {
            let link = format!("{}/posts/{}", cfg.site.base_url, p.slug);
            let upd = p
                .front_matter
                .date
                .map(|d| fmt_rfc3339(&d.with_timezone(&chrono::Utc)))
                .unwrap_or_default();
            entries.push_str(&format!(
                "  <entry>\n    <title>{}</title>\n    <link href=\"{}\" rel=\"alternate\"/>\n    \
                 <id>{}</id>\n    <updated>{}</updated>\n    <summary>{}</summary>\n  </entry>\n",
                xml_escape(&p.front_matter.title),
                xml_escape(&link),
                xml_escape(&link),
                xml_escape(&upd),
                xml_escape(&p.summary),
            ));
        }
        let author_email = if cfg.site.author.email.is_empty() {
            String::new()
        } else {
            format!(
                "\n    <email>{}</email>",
                xml_escape(&cfg.site.author.email)
            )
        };
        let body = format!(
            "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<feed xmlns=\"http://www.w3.org/2005/Atom\">\n  \
             <title>{}</title>\n  <link href=\"{}/feed.xml\" rel=\"self\" type=\"application/atom+xml\"/>\n  \
             <link href=\"{}/\" rel=\"alternate\" type=\"text/html\"/>\n  <updated>{}</updated>\n  \
             <author>\n    <name>{}</name>{}\n  </author>\n  <id>{}/</id>\n{}</feed>\n",
            xml_escape(&cfg.site.title),
            xml_escape(&cfg.site.base_url),
            xml_escape(&cfg.site.base_url),
            xml_escape(&updated),
            xml_escape(&cfg.site.author.name),
            author_email,
            xml_escape(&cfg.site.base_url),
            entries,
        );
        (
            "application/atom+xml; charset=utf-8".into(),
            body.into_bytes(),
        )
    }
}

/// Builds the sitemap.xml body (Go `SitemapHandler`).
pub fn build_sitemap(
    cfg: &blogflow_config::Config,
    idx: &blogflow_content::Index,
) -> (String, Vec<u8>, Option<chrono::DateTime<chrono::Utc>>) {
    let base = cfg.site.base_url.as_str();
    let mut urls = String::new();
    let mut last_mod: Option<chrono::DateTime<chrono::Utc>> = None;

    // Homepage entry from the most recent post.
    let mut home_lastmod = String::new();
    if let Some(first) = idx.posts.first() {
        if let Some(d) = first.front_matter.date {
            home_lastmod = format!("<lastmod>{}</lastmod>\n    ", d.format("%Y-%m-%d"));
            if last_mod.is_none_or(|m| d > m) {
                last_mod = Some(d);
            }
        }
    }
    urls.push_str(&format!(
        "  <url>\n    <loc>{}/</loc>\n    {}    <changefreq>daily</changefreq>\n    <priority>1.0</priority>\n  </url>\n",
        xml_escape(base),
        home_lastmod,
    ));

    for p in &idx.posts {
        push_url(
            &mut urls,
            &format!("{}/posts/{}", base, p.slug),
            "weekly",
            "0.8",
            p,
        );
        if let Some(d) = p.front_matter.date {
            if last_mod.is_none_or(|m| d > m) {
                last_mod = Some(d);
            }
        }
    }
    for p in &idx.pages {
        push_url(
            &mut urls,
            &format!("{}/{}", base, p.slug),
            "monthly",
            "0.6",
            p,
        );
        if let Some(d) = p.front_matter.date {
            if last_mod.is_none_or(|m| d > m) {
                last_mod = Some(d);
            }
        }
    }

    let body = format!(
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<urlset xmlns=\"http://www.sitemaps.org/schemas/sitemap/0.9\">\n{}</urlset>\n",
        urls
    );
    (
        "application/xml; charset=utf-8".into(),
        body.into_bytes(),
        last_mod,
    )
}

fn push_url(urls: &mut String, loc: &str, freq: &str, priority: &str, p: &Post) {
    let lastmod = p
        .front_matter
        .date
        .map(|d| format!("<lastmod>{}</lastmod>\n    ", d.format("%Y-%m-%d")))
        .unwrap_or_default();
    urls.push_str(&format!(
        "  <url>\n    <loc>{}</loc>\n    {}    <changefreq>{}</changefreq>\n    <priority>{}</priority>\n  </url>\n",
        xml_escape(loc),
        lastmod,
        freq,
        priority,
    ));
}

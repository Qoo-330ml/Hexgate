use hexgate_core::normalize_cloud_path;

use crate::parser::ParsedMedia;
use crate::tmdb::TmdbMatch;

/// Sanitize a single filename/directory segment for cloud storage & cross-platform safety.
pub fn sanitize_segment(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for ch in input.chars() {
        match ch {
            '/' | '\\' | ':' | '*' | '?' | '"' | '<' | '>' | '|' => out.push(' '),
            c if c.is_control() => {}
            c => out.push(c),
        }
    }
    out.split_whitespace().collect::<Vec<_>>().join(" ")
}

/// Render a target cloud path from template + parsed metadata + optional TMDB match.
pub fn render_target_path(
    base_dir: &str,
    template: &str,
    parsed: &ParsedMedia,
    tmdb: Option<&TmdbMatch>,
) -> String {
    let title = tmdb
        .map(|t| t.title.as_str())
        .filter(|s| !s.is_empty())
        .unwrap_or(&parsed.title);
    let orig_title = tmdb
        .map(|t| t.original_title.as_str())
        .filter(|s| !s.is_empty())
        .unwrap_or(title);
    let year = tmdb
        .and_then(|t| t.year)
        .or(parsed.year)
        .map(|y| y.to_string())
        .unwrap_or_default();
    let season = parsed.season.unwrap_or(1);
    let episode = parsed.episode.unwrap_or(1);
    let episode_end = parsed.episode_end.filter(|&end| end > episode);

    let effective_template = if template.trim().is_empty() {
        if parsed.season.is_some()
            || parsed.episode.is_some()
            || tmdb.is_some_and(|t| t.media_type.eq_ignore_ascii_case("tv"))
        {
            "{title} ({year})/Season {season:02}/{title} S{season:02}E{episode:02}{ext}"
        } else {
            "{title} ({year})/{title} ({year}){ext}"
        }
    } else {
        template
    };

    let has_explicit_end = effective_template.contains("{episode_end");
    let episode_pad_str = match (episode_end, has_explicit_end) {
        (Some(end), false) => format!("{episode:02}-E{end:02}"),
        _ => format!("{episode:02}"),
    };
    let episode_raw_str = match (episode_end, has_explicit_end) {
        (Some(end), false) => format!("{episode}-E{end}"),
        _ => episode.to_string(),
    };
    let episode_end_pad = episode_end.map(|e| format!("{e:02}")).unwrap_or_default();
    let episode_end_raw = episode_end.map(|e| e.to_string()).unwrap_or_default();

    let rendered = effective_template
        .replace("{title}", &sanitize_segment(title))
        .replace("{original_title}", &sanitize_segment(orig_title))
        .replace("{year}", &year)
        .replace("{season:02}", &format!("{season:02}"))
        .replace("{season}", &season.to_string())
        .replace("{episode_end:02}", &episode_end_pad)
        .replace("{episode_end}", &episode_end_raw)
        .replace("{episode:02}", &episode_pad_str)
        .replace("{episode}", &episode_raw_str)
        .replace("{quality}", &parsed.resolution)
        .replace("{source}", &parsed.source)
        .replace("{codec}", &parsed.video_codec)
        .replace("{ext}", &parsed.ext)
        .replace(" ()", "");

    let base = base_dir.trim_end_matches('/');
    normalize_cloud_path(&format!("{base}/{rendered}"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::parser::parse_media_filename;

    #[test]
    fn renders_movie_and_tv_templates() {
        let p = parse_media_filename("Severance.S02E05.1080p.mkv");
        let tm = TmdbMatch {
            tmdb_id: 95396,
            title: "人生切割术".into(),
            original_title: "Severance".into(),
            year: Some(2022),
            media_type: "tv".into(),
            poster_path: String::new(),
            backdrop_path: String::new(),
        };
        let path = render_target_path(
            "/Media/TV",
            "{title} ({year})/Season {season:02}/{title} S{season:02}E{episode:02}{ext}",
            &p,
            Some(&tm),
        );
        assert_eq!(
            path,
            "/Media/TV/人生切割术 (2022)/Season 02/人生切割术 S02E05.mkv"
        );

        let multi = parse_media_filename("Severance.S02E05-E06.1080p.mkv");
        let multi_path = render_target_path(
            "/Media/TV",
            "{title} ({year})/Season {season:02}/{title} S{season:02}E{episode:02}{ext}",
            &multi,
            Some(&tm),
        );
        assert_eq!(
            multi_path,
            "/Media/TV/人生切割术 (2022)/Season 02/人生切割术 S02E05-E06.mkv"
        );
    }
}

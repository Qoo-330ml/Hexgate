use std::path::Path;
use std::sync::OnceLock;

use regex::Regex;
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum MediaKind {
    Movie,
    Tv,
    Anime,
    Unknown,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ParsedMedia {
    pub raw_name: String,
    pub ext: String,
    pub kind: Option<MediaKind>,
    pub title: String,
    pub year: Option<i32>,
    pub season: Option<i32>,
    pub episode: Option<i32>,
    pub episode_end: Option<i32>,
    pub air_date: Option<String>,
    pub resolution: String,
    pub source: String,
    pub video_codec: String,
    pub hdr: String,
    pub audio_codec: String,
    pub release_group: String,
    pub has_chinese_sub: bool,
}

fn re_sxe() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)\bS(\d{1,2})[.\s_-]*E(\d{1,4})(?:\s*(?:[-~]\s*E?|E)\s*(\d{1,4}))?\b")
            .unwrap()
    })
}

fn re_nxm() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)\b(\d{1,2})x(\d{1,3})\b").unwrap())
}

fn re_cn_ep() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?:第\s*(\d{1,2})\s*季\s*)?第\s*(\d{1,4})\s*[集话話]").unwrap())
}

fn re_ep_only() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)(?:\bEP?|[\[\s_-])(\d{2,4})(?:v\d)?(?:[\]\s_.-]|$)").unwrap())
}

fn re_anime_dash() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)^\[([^\]]+)\]\s*(.+?)\s*[-–]\s*(\d{1,4})(?:v\d)?\b").unwrap())
}

fn re_year() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?:^|[\s.(\[_-])((?:19|20)\d{2})(?:$|[\s.)\]_-])").unwrap())
}

fn re_date() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"\b((?:19|20)\d{2})[.-](\d{2})[.-](\d{2})\b").unwrap())
}

fn re_resolution() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"(?i)\b(2160p|4K|UHD|1080p|1080i|720p|576p|480p)\b").unwrap())
}

fn re_source() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)\b(REMUX|Blu-?Ray|BDRip|WEB-?DL|WEBRip|HDTV|DVDRip|HQDVDRip|NF|AMZN|DSNP|ATVP)\b")
            .unwrap()
    })
}

fn re_vcodec() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)\b(H\.?265|x265|HEVC|H\.?264|x264|AVC|AV1|VP9|MPEG-?2)\b").unwrap()
    })
}

fn re_hdr() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)\b(Dolby[\s.]?Vision|DoVi|DV|HDR10\+|HDR10|HDR|HLG|SDR)\b").unwrap()
    })
}

fn re_audio() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)\b(TrueHD|Atmos|DTS-?HD[\s.]?MA|DTS-?X|DTS|DDP?5\.1|EAC3|AC3|FLAC|AAC)\b")
            .unwrap()
    })
}

fn re_cn_sub() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| {
        Regex::new(r"(?i)(?:简繁|繁简|双语|雙語|中字|简中|繁中|国语|國語|(?:^|[\s.\[\(_\-])(?:CHS|CHT|SC|TC|BIG5|GB)(?:$|[\s.\]\)\-_]))")
            .unwrap()
    })
}

fn re_brackets() -> &'static Regex {
    static R: OnceLock<Regex> = OnceLock::new();
    R.get_or_init(|| Regex::new(r"\[[^\]]*\]|【[^】]*】|\([^)]*\)").unwrap())
}

/// Parse a video filename (or path) into structured media metadata.
pub fn parse_media_filename(name_or_path: &str) -> ParsedMedia {
    let file_name = Path::new(name_or_path)
        .file_name()
        .and_then(|s| s.to_str())
        .unwrap_or(name_or_path);
    let ext = Path::new(file_name)
        .extension()
        .and_then(|s| s.to_str())
        .map(|s| format!(".{}", s.to_ascii_lowercase()))
        .unwrap_or_default();
    let stem = file_name
        .strip_suffix(&ext)
        .or_else(|| file_name.rsplit_once('.').map(|(s, _)| s))
        .unwrap_or(file_name);

    let mut out = ParsedMedia {
        raw_name: file_name.to_owned(),
        ext,
        has_chinese_sub: re_cn_sub().is_match(stem),
        ..Default::default()
    };

    if let Some(m) = re_resolution().find(stem) {
        let r = m.as_str().to_ascii_uppercase();
        out.resolution = if r == "4K" || r == "UHD" {
            "2160p".into()
        } else {
            m.as_str().to_ascii_lowercase()
        };
    }
    if let Some(m) = re_source().find(stem) {
        out.source = m.as_str().to_owned();
    }
    if let Some(m) = re_vcodec().find(stem) {
        let v = m.as_str().to_ascii_uppercase();
        out.video_codec = if v.contains("265") || v == "HEVC" {
            "HEVC".into()
        } else if v.contains("264") || v == "AVC" {
            "AVC".into()
        } else {
            v
        };
    }
    if let Some(m) = re_hdr().find(stem) {
        out.hdr = m.as_str().to_owned();
    }
    if let Some(m) = re_audio().find(stem) {
        out.audio_codec = m.as_str().to_owned();
    }

    // Track earliest cut index to cleanly isolate the title
    let mut title_cut = stem.len();

    // 1. Anime `[SubGroup] Title - 01` pattern
    if let Some(caps) = re_anime_dash().captures(stem) {
        out.release_group = caps[1].trim().to_owned();
        out.title = clean_title(&caps[2]);
        out.season = Some(1);
        out.episode = caps[3].parse::<i32>().ok();
        out.kind = Some(MediaKind::Anime);
    }

    // 2. Standard `S01E02` / `S01E02-E03`
    if out.episode.is_none()
        && let Some(caps) = re_sxe().captures(stem) {
            if let Some(m) = caps.get(0) {
                title_cut = title_cut.min(m.start());
            }
            out.season = caps[1].parse::<i32>().ok();
            out.episode = caps[2].parse::<i32>().ok();
            out.episode_end = caps.get(3).and_then(|m| m.as_str().parse::<i32>().ok());
            out.kind = Some(MediaKind::Tv);
        }

    // 3. `1x02`
    if out.episode.is_none()
        && let Some(caps) = re_nxm().captures(stem) {
            if let Some(m) = caps.get(0) {
                title_cut = title_cut.min(m.start());
            }
            out.season = caps[1].parse::<i32>().ok();
            out.episode = caps[2].parse::<i32>().ok();
            out.kind = Some(MediaKind::Tv);
        }

    // 4. Chinese `第1季第02集` / `第05话`
    if out.episode.is_none()
        && let Some(caps) = re_cn_ep().captures(stem) {
            if let Some(m) = caps.get(0) {
                title_cut = title_cut.min(m.start());
            }
            out.season = caps
                .get(1)
                .and_then(|m| m.as_str().parse::<i32>().ok())
                .or(Some(1));
            out.episode = caps[2].parse::<i32>().ok();
            out.kind = Some(MediaKind::Tv);
        }

    // 5. Variety show date `2025.03.14`
    if let Some(caps) = re_date().captures(stem) {
        out.air_date = Some(format!("{}-{}-{}", &caps[1], &caps[2], &caps[3]));
        if out.year.is_none() {
            out.year = caps[1].parse::<i32>().ok();
        }
        if let Some(m) = caps.get(0) {
            title_cut = title_cut.min(m.start());
        }
        if out.kind.is_none() {
            out.kind = Some(MediaKind::Tv);
        }
    }

    // 6. Year extraction (avoid colliding with 1080/2160 and leading numeric titles like `2001 A Space Odyssey`)
    if out.year.is_none() {
        let mut chosen: Option<(i32, usize)> = None;
        for caps in re_year().captures_iter(stem) {
            if let Ok(y) = caps[1].parse::<i32>()
                && (1920..=2035).contains(&y)
                && let Some(m) = caps.get(0)
            {
                let prefix = &stem[..m.start().min(title_cut)];
                let cleaned_prefix = clean_title(&re_brackets().replace_all(prefix, " "));
                if !cleaned_prefix.is_empty() {
                    chosen = Some((y, m.start()));
                }
            }
        }
        if let Some((y, cut_pos)) = chosen {
            out.year = Some(y);
            title_cut = title_cut.min(cut_pos);
        }
    }

    // 7. Fallback anime bracket episode `[03]` / `EP03` when no movie year found
    if out.episode.is_none() && out.year.is_none()
        && let Some(caps) = re_ep_only().captures(stem)
            && let Ok(ep) = caps[1].parse::<i32>()
                && ep > 0 && ep < 2000 && ep != 1080 && ep != 2160 && ep != 720 && ep != 480 {
                    out.episode = Some(ep);
                    out.season = Some(1);
                    out.kind = Some(MediaKind::Anime);
                    if let Some(m) = caps.get(0) {
                        title_cut = title_cut.min(m.start());
                    }
                }

    // Cut title before resolution/source/codec markers too
    for re in [re_resolution(), re_source(), re_vcodec()] {
        if let Some(m) = re.find(stem) {
            title_cut = title_cut.min(m.start());
        }
    }

    if out.title.is_empty() {
        let prefix = &stem[..title_cut.min(stem.len())];
        let stripped = re_brackets().replace_all(prefix, " ");
        out.title = clean_title(&stripped);
    }

    // Extract release group from trailing `-Group`
    if out.release_group.is_empty()
        && let Some((_, grp)) = stem.rsplit_once('-') {
            let grp = grp.trim();
            if !grp.is_empty() && grp.len() <= 24 && !grp.contains(' ') {
                out.release_group = grp.to_owned();
            }
        }

    if out.kind.is_none() {
        out.kind = if out.season.is_some() || out.episode.is_some() {
            Some(MediaKind::Tv)
        } else {
            Some(MediaKind::Movie)
        };
    }

    out
}

fn clean_title(raw: &str) -> String {
    raw.replace(['.', '_', '　'], " ")
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ")
        .trim_matches(|c: char| c == '-' || c == '–' || c.is_whitespace())
        .to_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_movie_tv_anime_and_chinese_filenames() {
        let m = parse_media_filename(
            "Oppenheimer.2023.2160p.UHD.BluRay.REMUX.DV.HDR10+.HEVC.TrueHD.7.1.Atmos-FGT.mkv",
        );
        assert_eq!(m.kind, Some(MediaKind::Movie));
        assert_eq!(m.title, "Oppenheimer");
        assert_eq!(m.year, Some(2023));
        assert_eq!(m.resolution, "2160p");
        assert_eq!(m.video_codec, "HEVC");
        assert_eq!(m.release_group, "FGT");

        let tv = parse_media_filename("Severance.S02E05.1080p.ATVP.WEB-DL.H.264.DDP5.1-NTb.mkv");
        assert_eq!(tv.kind, Some(MediaKind::Tv));
        assert_eq!(tv.title, "Severance");
        assert_eq!(tv.season, Some(2));
        assert_eq!(tv.episode, Some(5));
        assert_eq!(tv.resolution, "1080p");
        assert_eq!(tv.video_codec, "AVC");

        let anime = parse_media_filename("[ANi] 葬送的芙莉莲 - 12 [1080P][Baha][WEB-DL][CHT].mp4");
        assert_eq!(anime.kind, Some(MediaKind::Anime));
        assert_eq!(anime.release_group, "ANi");
        assert_eq!(anime.title, "葬送的芙莉莲");
        assert_eq!(anime.season, Some(1));
        assert_eq!(anime.episode, Some(12));
        assert!(anime.has_chinese_sub);

        let cn = parse_media_filename("庆余年 第2季第08集 2160p.mp4");
        assert_eq!(cn.kind, Some(MediaKind::Tv));
        assert_eq!(cn.title, "庆余年");
        assert_eq!(cn.season, Some(2));
        assert_eq!(cn.episode, Some(8));
    }

    #[test]
    fn parses_multi_episode_numeric_titles_and_avoids_cn_sub_false_positives() {
        let multi1 = parse_media_filename("Friends.S01E01-E02.1080p.mkv");
        assert_eq!(multi1.season, Some(1));
        assert_eq!(multi1.episode, Some(1));
        assert_eq!(multi1.episode_end, Some(2));

        let multi2 = parse_media_filename("Friends.S01E03-04.1080p.mkv");
        assert_eq!(multi2.episode, Some(3));
        assert_eq!(multi2.episode_end, Some(4));

        let multi3 = parse_media_filename("Friends.S01E05E06.1080p.mkv");
        assert_eq!(multi3.episode, Some(5));
        assert_eq!(multi3.episode_end, Some(6));

        let odyssey = parse_media_filename("2001.A.Space.Odyssey.1968.2160p.BluRay.mkv");
        assert_eq!(odyssey.title, "2001 A Space Odyssey");
        assert_eq!(odyssey.year, Some(1968));

        let odyssey_no_year = parse_media_filename("2001.A.Space.Odyssey.2160p.mkv");
        assert_eq!(odyssey_no_year.title, "2001 A Space Odyssey");
        assert_eq!(odyssey_no_year.year, None);

        let escape = parse_media_filename("Escape.Plan.2013.4GB.1080p.mkv");
        assert!(!escape.has_chinese_sub);

        let real_chs = parse_media_filename("Escape.Plan.2013.1080p.CHS.mkv");
        assert!(real_chs.has_chinese_sub);
    }
}

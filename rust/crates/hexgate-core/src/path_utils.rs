use std::collections::HashSet;
use std::path::{Component, Path, PathBuf};

/// Conservative filename byte cap matching Hexgate's `strmpath.MaxOutputNameBytes`.
pub const MAX_OUTPUT_NAME_BYTES: usize = 240;

pub fn normalize_cloud_path(raw: &str) -> String {
    let replaced = raw.trim().replace('\\', "/");
    let mut parts = Vec::new();
    for seg in replaced.split('/') {
        if seg.is_empty() || seg == "." {
            continue;
        }
        if seg == ".." {
            parts.pop();
            continue;
        }
        parts.push(seg);
    }
    if parts.is_empty() {
        "/".to_owned()
    } else {
        format!("/{}", parts.join("/"))
    }
}

pub fn join_cloud_path(base: &str, name: &str) -> String {
    let base = normalize_cloud_path(base);
    let name = name.trim().trim_matches('/');
    if name.is_empty() {
        return base;
    }
    if base == "/" {
        format!("/{name}")
    } else {
        format!("{base}/{name}")
    }
}

pub fn strip_path_prefix(cloud_path: &str, strip_levels: usize) -> String {
    let normalized = normalize_cloud_path(cloud_path);
    let segments: Vec<&str> = normalized
        .trim_start_matches('/')
        .split('/')
        .filter(|s| !s.is_empty())
        .collect();
    if strip_levels >= segments.len() {
        segments.last().copied().unwrap_or_default().to_owned()
    } else {
        segments[strip_levels..].join("/")
    }
}

pub fn extension_lower(path: &str) -> String {
    Path::new(path)
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| format!(".{}", e.to_ascii_lowercase()))
        .unwrap_or_default()
}

pub fn build_ext_set(exts: &[String]) -> HashSet<String> {
    exts.iter()
        .map(|e| {
            let trimmed = e.trim().to_ascii_lowercase();
            if trimmed.starts_with('.') {
                trimmed
            } else {
                format!(".{trimmed}")
            }
        })
        .filter(|e| e.len() > 1)
        .collect()
}

/// Safely join a relative cloud path onto an output root directory, preventing path traversal
/// and truncating overly long file names while keeping the `.strm` or metadata extension.
pub fn safe_output_path(root: &Path, relative_cloud_path: &str, replace_ext: Option<&str>) -> PathBuf {
    let mut out = root.to_path_buf();
    let rel = Path::new(relative_cloud_path);
    let components: Vec<String> = rel
        .components()
        .filter_map(|c| match c {
            Component::Normal(os) => Some(os.to_string_lossy().into_owned()),
            _ => None,
        })
        .collect();

    if components.is_empty() {
        return out;
    }

    for seg in &components[..components.len() - 1] {
        out.push(truncate_utf8_bytes(seg, MAX_OUTPUT_NAME_BYTES));
    }

    let last = &components[components.len() - 1];
    let final_name = if let Some(new_ext) = replace_ext {
        let stem = Path::new(last)
            .file_stem()
            .and_then(|s| s.to_str())
            .unwrap_or(last);
        let suffix = if new_ext.starts_with('.') {
            new_ext.to_owned()
        } else {
            format!(".{new_ext}")
        };
        let max_stem = MAX_OUTPUT_NAME_BYTES.saturating_sub(suffix.len());
        format!("{}{}", truncate_utf8_bytes(stem, max_stem), suffix)
    } else {
        truncate_utf8_bytes(last, MAX_OUTPUT_NAME_BYTES)
    };

    out.push(final_name);
    out
}

pub fn truncate_utf8_bytes(s: &str, max_bytes: usize) -> String {
    if s.len() <= max_bytes {
        return s.to_owned();
    }
    let mut end = max_bytes;
    while end > 0 && !s.is_char_boundary(end) {
        end -= 1;
    }
    s[..end].to_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normalizes_and_strips_paths() {
        assert_eq!(normalize_cloud_path("/Movies//2025/../Demo.mkv"), "/Movies/Demo.mkv");
        assert_eq!(strip_path_prefix("/媒体库/电影/Demo.mkv", 1), "电影/Demo.mkv");
        assert_eq!(strip_path_prefix("/媒体库/电影/Demo.mkv", 2), "Demo.mkv");
    }

    #[test]
    fn builds_safe_strm_output_path() {
        let out = safe_output_path(Path::new("/strm"), "../Movies/Inception (2010).mkv", Some(".strm"));
        assert_eq!(out, PathBuf::from("/strm/Movies/Inception (2010).strm"));
    }
}

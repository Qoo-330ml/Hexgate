//! Resource sources (PanSou, Anime, Dian115, PT, TG) and downloaders (qBittorrent, Transmission).

pub mod anime;
pub mod dian115;
pub mod downloaders;
pub mod pansou;
pub mod pt;
pub mod tg;

use async_trait::async_trait;
use hexgate_core::Result;
use hexgate_subscription::CandidateInput;
use serde::{Deserialize, Serialize};
use sha2::{Digest as _, Sha256};

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SearchQuery {
    pub keyword: String,
    pub tmdb_id: Option<i64>,
    pub imdb_id: Option<String>,
    pub media_type: String,
    pub season: Option<i32>,
    pub episode: Option<i32>,
}

#[async_trait]
pub trait ResourceSource: Send + Sync {
    fn id(&self) -> &str;
    fn kind(&self) -> &str;
    async fn search(&self, query: &SearchQuery) -> Result<Vec<CandidateInput>>;
}

pub fn make_fingerprint(source_kind: &str, url_or_id: &str) -> String {
    let mut h = Sha256::new();
    h.update(source_kind.as_bytes());
    h.update(b":");
    h.update(url_or_id.trim().as_bytes());
    hex::encode(&h.finalize()[..16])
}

pub use anime::AnimeRssSource;
pub use dian115::Dian115Source;
pub use downloaders::{DownloaderClient, DownloaderTask, QBittorrentClient, TransmissionClient};
pub use pansou::PanSouSource;
pub use pt::{CustomPtAdapterDef, PtTorznabSource};
pub use tg::{extract_cloud_and_magnet_links, TgChannelSource};

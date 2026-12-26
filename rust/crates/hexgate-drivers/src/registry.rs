use std::sync::Arc;

use dashmap::DashMap;
use hexgate_core::{StorageDriver, VfsKind};
use serde::Serialize;

#[derive(Debug, Clone, Serialize)]
pub struct DriverSummary {
    pub name: String,
    pub kind: VfsKind,
}

/// Lock-free runtime registry of all configured storage drivers (115, 123pan, alipan, cloud189,
/// guangyapan, openlist, webdav, local).
#[derive(Clone, Default)]
pub struct DriverRegistry {
    drivers: Arc<DashMap<String, Arc<dyn StorageDriver>>>,
}

impl DriverRegistry {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn register(&self, name: impl Into<String>, driver: Arc<dyn StorageDriver>) {
        self.drivers.insert(name.into(), driver);
    }

    pub fn unregister(&self, name: &str) {
        self.drivers.remove(name);
    }

    pub fn clear(&self) {
        self.drivers.clear();
    }

    pub fn get(&self, name: &str) -> Option<Arc<dyn StorageDriver>> {
        self.drivers.get(name).map(|v| v.value().clone())
    }

    pub fn default_115(&self) -> Option<Arc<dyn StorageDriver>> {
        self.drivers
            .iter()
            .find(|e| e.value().kind() == VfsKind::P115)
            .map(|e| e.value().clone())
    }

    pub fn list(&self) -> Vec<DriverSummary> {
        self.drivers
            .iter()
            .map(|e| DriverSummary {
                name: e.key().clone(),
                kind: e.value().kind(),
            })
            .collect()
    }
}

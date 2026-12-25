//! All non-115 storage drivers + LocalFS + DualDriver115 + runtime DriverRegistry.

pub mod alipan;
pub mod cloud189;
pub mod dual115;
pub mod guangyapan;
pub mod local;
pub mod openlist;
pub mod pan123;
pub mod registry;
pub mod webdav;

pub use alipan::AlipanDriver;
pub use cloud189::Cloud189Driver;
pub use dual115::DualDriver115;
pub use guangyapan::GuangyaDriver;
pub use local::LocalFsDriver;
pub use openlist::OpenListDriver;
pub use pan123::Pan123Driver;
pub use registry::DriverRegistry;
pub use webdav::WebDavDriver;

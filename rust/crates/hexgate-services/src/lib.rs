//! Domain services hub: HexPool, MediaSegments, EmbyMonitor, Notification,
//! IpLocation, Economy, Payment, and Unified FileManager.

pub mod economy;
pub mod embymonitor;
pub mod filemanager;
pub mod hexpool;
pub mod iplocation;
pub mod mediasegments;
pub mod notification;
pub mod payment;

use hexgate_db::Store;
use hexgate_drivers::DriverRegistry;
use hexgate_p115::Pool115;

pub use economy::{CheckinResult, CouponClaimResult, EconomyService};
pub use embymonitor::{ActivePlaybackSession, EmbyMonitorService, MonitorStatus, RiskAlert};
pub use filemanager::FileManagerService;
pub use hexpool::{ChallengeRequest, ChallengeResponse, HexPoolService, HexPoolStats};
pub use iplocation::{IpLocation, IpLocationService};
pub use mediasegments::{MediaSegmentsService, SegmentLookupQuery};
pub use notification::{NotificationChannel, NotificationMessage, NotificationService};
pub use payment::{
    sign_epay_params, verify_epay_signature, CreateOrderRequest, OrderSummary, PaymentService,
};

#[derive(Clone)]
pub struct ServicesHub {
    pub hexpool: HexPoolService,
    pub segments: MediaSegmentsService,
    pub monitor: EmbyMonitorService,
    pub notifications: NotificationService,
    pub iplocation: IpLocationService,
    pub economy: EconomyService,
    pub payment: PaymentService,
    pub filemanager: FileManagerService,
}

impl ServicesHub {
    pub fn new(store: Store, pool115: Pool115, drivers: DriverRegistry) -> Self {
        Self {
            hexpool: HexPoolService::new(store.clone(), pool115),
            segments: MediaSegmentsService::new(store.clone()),
            monitor: EmbyMonitorService::new(store.clone()),
            notifications: NotificationService::new(),
            iplocation: IpLocationService::new(store.clone()),
            economy: EconomyService::new(store.clone()),
            payment: PaymentService::new(store.clone()),
            filemanager: FileManagerService::new(drivers, store),
        }
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use super::*;
    use hexgate_db::Database;

    #[tokio::test]
    async fn economy_checkin_and_payment_signature_roundtrip() {
        let db = Database::open_in_memory().await.unwrap();
        let eco = EconomyService::new(db.store());
        eco.ensure_user_account("u-1", "alice").await.unwrap();

        let first = eco.daily_checkin("u-1").await.unwrap();
        assert!(!first.already_checked_in);
        assert_eq!(first.reward_granules, 10);
        assert_eq!(first.balance_after, 10);

        let second = eco.daily_checkin("u-1").await.unwrap();
        assert!(second.already_checked_in);
        assert_eq!(second.balance_after, 10);

        let mut params = BTreeMap::new();
        params.insert("pid".into(), "1001".into());
        params.insert("money".into(), "9.90".into());
        params.insert("out_trade_no".into(), "HX12345".into());
        let sign = sign_epay_params(&params, "topsecret");
        assert!(verify_epay_signature(&params, "topsecret", &sign));
        assert!(!verify_epay_signature(&params, "wrong", &sign));
    }

    #[tokio::test]
    async fn emby_monitor_detects_concurrent_ip_risk() {
        let db = Database::open_in_memory().await.unwrap();
        let monitor = EmbyMonitorService::new(db.store());
        let s1 = ActivePlaybackSession {
            session_id: "s1".into(),
            user_id: "u1".into(),
            user_name: "bob".into(),
            item_id: "m1".into(),
            item_name: "Dune".into(),
            client_ip: "1.1.1.1".into(),
            device_name: "Apple TV".into(),
            client_name: "Infuse".into(),
            started_at: String::new(),
            last_seen_at: String::new(),
            last_seen_instant: None,
        };
        assert!(monitor.record_playback(s1, 1).await.unwrap().is_none());

        let s2 = ActivePlaybackSession {
            session_id: "s2".into(),
            user_id: "u1".into(),
            user_name: "bob".into(),
            item_id: "m2".into(),
            item_name: "Oppenheimer".into(),
            client_ip: "2.2.2.2".into(),
            device_name: "iPhone".into(),
            client_name: "VidHub".into(),
            started_at: String::new(),
            last_seen_at: String::new(),
            last_seen_instant: None,
        };
        let alert = monitor.record_playback(s2, 1).await.unwrap().unwrap();
        assert_eq!(alert.distinct_ips, 2);
        assert_eq!(alert.risk_type, "concurrent_ip_exceeded");
    }

    #[test]
    fn hexpool_sign_check_and_notification_throttle() {
        assert_eq!(hexpool::parse_sign_check("0-1023").unwrap(), (0, 1023));
        assert!(hexpool::parse_sign_check("100-50").is_err());

        let svc = NotificationService::new();
        assert!(!svc.should_suppress("k1", 60));
        assert!(svc.should_suppress("k1", 60));
        assert!(iplocation::is_private_or_loopback("192.168.1.10"));
        assert!(!iplocation::is_private_or_loopback("8.8.8.8"));
    }
}

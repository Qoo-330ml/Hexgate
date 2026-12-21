package ptcatalog

import "testing"

func TestBuiltinCatalogAndMatching(t *testing.T) {
	list := BuiltinPresets()
	if len(list) < 25 {
		t.Fatalf("expected >= 25 builtin presets, got %d", len(list))
	}

	seen := map[string]bool{}
	for _, p := range list {
		if p.ID == "" || p.BaseURL == "" {
			t.Fatalf("invalid preset: %+v", p)
		}
		if seen[p.ID] {
			t.Fatalf("duplicate builtin id: %s", p.ID)
		}
		seen[p.ID] = true
		if len(p.EffectiveDomains()) == 0 {
			t.Fatalf("preset %s has no domains", p.ID)
		}
	}

	mteam, ok := FindBuiltinByID("m-team")
	if !ok || mteam.ID != "mteam" || mteam.Driver != DriverMTeamAPI || mteam.SupportsCookie() {
		t.Fatalf("unexpected mteam preset: %+v ok=%v", mteam, ok)
	}

	hdsky, ok := MatchPresetByHost(list, "https://hdsky.me/torrents.php")
	if !ok || hdsky.ID != "hdsky" || !hdsky.SupportsCookie() {
		t.Fatalf("expected hdsky match, got %+v ok=%v", hdsky, ok)
	}

	hdhome, ok := MatchPresetByHost(list, ".hdhome.org")
	if !ok || hdhome.ID != "hdhome" {
		t.Fatalf("expected hdhome match for .hdhome.org, got %+v ok=%v", hdhome, ok)
	}

	chd, ok := MatchPresetByHost(list, "chdbits.co")
	if !ok || chd.ID != "chdbits" {
		t.Fatalf("expected chdbits mirror match, got %+v ok=%v", chd, ok)
	}

	hhan, ok := FindBuiltinByID("hhanclub")
	if !ok || hhan.BaseURL != "https://hhanclub.net" {
		t.Fatalf("expected hhanclub default base_url https://hhanclub.net, got %+v ok=%v", hhan, ok)
	}
	if matched, ok := MatchPresetByHost(list, "hhanclub.net"); !ok || matched.ID != "hhanclub" {
		t.Fatalf("expected hhanclub.net match, got %+v ok=%v", matched, ok)
	}
	if matched, ok := MatchPresetByHost(list, "hhanclub.top"); !ok || matched.ID != "hhanclub" {
		t.Fatalf("expected legacy hhanclub.top match, got %+v ok=%v", matched, ok)
	}

	pter, ok := FindBuiltinByID("pter")
	if !ok || pter.BaseURL != "https://pterclub.net" {
		t.Fatalf("expected pter default base_url https://pterclub.net, got %+v ok=%v", pter, ok)
	}
	if pter.AnnouncementConfirm == nil || pter.AnnouncementConfirm.Path != "/index.php" || pter.AnnouncementConfirm.Body["do"] != "confirm-news" {
		t.Fatalf("expected pter announcement confirm rule, got %+v", pter.AnnouncementConfirm)
	}
	cloned := pter.Clone()
	cloned.AnnouncementConfirm.Body["do"] = "mutated"
	if pter.AnnouncementConfirm.Body["do"] != "confirm-news" {
		t.Fatalf("expected Clone to deep-copy AnnouncementConfirm.Body")
	}
	if matched, ok := MatchPresetByHost(list, "pterclub.net"); !ok || matched.ID != "pter" {
		t.Fatalf("expected pterclub.net match, got %+v ok=%v", matched, ok)
	}
	if matched, ok := MatchPresetByHost(list, "pterclub.com"); !ok || matched.ID != "pter" {
		t.Fatalf("expected legacy pterclub.com match, got %+v ok=%v", matched, ok)
	}

	// Keepalive & checkin metadata checks
	if mteam.EffectiveKeepaliveMode() != KeepaliveModeManualOnly || mteam.SupportsCheckin() || mteam.EffectiveInactivityDays() != 40 {
		t.Fatalf("expected mteam manual_only & no checkin & 40d threshold, got %+v", mteam)
	}
	if hdsky.EffectiveKeepaliveMode() != KeepaliveModeWebVisit || hdsky.SupportsCheckin() {
		t.Fatalf("expected hdsky web_visit & checkin disabled (captcha), got %+v", hdsky)
	}
	if !pter.SupportsCheckin() || pter.Checkin == nil || pter.Checkin.Path != "/attendance-ajax.php" {
		t.Fatalf("expected pter ajax checkin support, got %+v", pter.Checkin)
	}
	if audiences, ok := FindBuiltinByID("audiences"); !ok || audiences.SupportsCheckin() {
		t.Fatalf("expected audiences checkin unsupported, got %+v", audiences)
	}
	if hdhome, ok := FindBuiltinByID("hdhome"); !ok || !hdhome.SupportsCheckin() || hdhome.Checkin.Path != "/attendance.php" {
		t.Fatalf("expected hdhome standard attendance.php support, got %+v", hdhome)
	}
	if ttg, ok := FindBuiltinByID("ttg"); !ok || ttg.SupportsCheckin() || ttg.EffectiveKeepalivePath() != "/my.php" {
		t.Fatalf("expected ttg my.php keepalive & checkin unsupported, got %+v", ttg)
	}
}

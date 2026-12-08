package organizer

import (
	"path/filepath"
	"testing"
)

func TestAnimeRomajiDirtyBatchRecognition(t *testing.T) {
	tests := []struct {
		filename string
		title    string
		year     int
		season   int
		episode  int
	}{
		{`Demon.Slayer.S01E01.2019.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-4K动漫组.mkv`, "Demon Slayer", 2019, 1, 1},
		{`Tenki.no.Ko.2019.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-YYeTs.mp4`, "Tenki no Ko", 2019, 0, 0},
		{`Kimi.no.Na.wa.2016.JAPANESE.2160p.UHD.BluRay.HEVC.DTS-X.7.1-SDR.mkv`, "Kimi no Na wa", 2016, 0, 0},
		{`Suzume.no.Tojimari.2022.JAPANESE.1080p.WEB-DL.AAC2.0.H264-盗贴不死.mkv`, "Suzume no Tojimari", 2022, 0, 0},
		{`Sen.to.Chihiro.no.Kamikakushi.2001.JAPANESE.1080p.BluRay.x265.10bit.FLAC.2.0-动漫先锋.mkv`, "Sen to Chihiro no Kamikakushi", 2001, 0, 0},
		{`Hauru.no.Ugoku.Shiro.2004.JAPANESE.2160p.UHD.BluRay.HEVC.DTS-HD.MA.6.1.mkv`, "Hauru no Ugoku Shiro", 2004, 0, 0},
		{`Byousoku.5.Centimeter.2007.JAPANESE.1080p.BluRay.x264.AAC-猪猪字幕组.mp4`, "Byousoku 5 Centimeter", 2007, 0, 0},
		{`Kotonoha.no.Niwa.2013.JAPANESE.1080p.BluRay.x264.FLAC-诸神字幕组.mkv`, "Kotonoha no Niwa", 2013, 0, 0},
		{`Ookami.Kodomo.no.Ame.to.Yuki.2012.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv`, "Ookami Kodomo no Ame to Yuki", 2012, 0, 0},
		{`Shingeki.no.Kyojin.S01E01.2013.JAPANESE.1080p.BluRay.x264.FLAC-动漫国字幕组.mkv`, "Shingeki no Kyojin", 2013, 1, 1},
		{`Shingeki.no.Kyojin.S03E18.2019.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.mkv`, "Shingeki no Kyojin", 2019, 3, 18},
		{`Toukyou.Guuru.S01E01.2014.JAPANESE.1080p.BluRay.x264.AAC-极影字幕社.mp4`, "Toukyou Guuru", 2014, 1, 1},
		{`Wan.Panman.S01E01.2015.JAPANESE.1080p.WEB-DL.H264.AAC-幻樱字幕组.mkv`, "Wan Panman", 2015, 1, 1},
		{`Mobu.Saiko.100.S01E01.2016.JAPANESE.1080p.BluRay.x265.10bit.FLAC.mkv`, "Mobu Saiko 100", 2016, 1, 1},
		{`Hagane.no.Renkinjutsushi.S01E01.2009.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-漫游字幕组.mkv`, "Hagane no Renkinjutsushi", 2009, 1, 1},
		{`Desu.Noto.S01E01.2006.JAPANESE.1080p.BluRay.x264.AAC-华盟字幕社.mp4`, "Desu Noto", 2006, 1, 1},
		{`Kauboi.Bibappu.S01E01.1998.JAPANESE.1080p.BluRay.x264.FLAC.mkv`, "Kauboi Bibappu", 1998, 1, 1},
		{`Shin.Seiki.Evangerion.S01E01.1995.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-新版.mkv`, "Shin Seiki Evangerion", 1995, 1, 1},
		{`Sodo.Ato.Onrain.S01E01.2012.JAPANESE.1080p.BluRay.x264.AAC-动漫国字幕组.mp4`, "Sodo Ato Onrain", 2012, 1, 1},
		{`Jujutsu.Kaisen.0.2021.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-4K动漫组.mkv`, "Jujutsu Kaisen 0", 2021, 0, 0},
		{`Kimetsu.no.Yaiba.Mugen.Ressha.2020.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-悠哈璃羽字幕组.mkv`, "Kimetsu no Yaiba Mugen Ressha", 2020, 0, 0},
		{`Spy.x.Family.S01E01.2022.JAPANESE.1080p.WEB-DL.H264.AAC-动漫先锋.mkv`, "Spy x Family", 2022, 1, 1},
		{`Frieren.S01E01.2023.JAPANESE.2160p.WEB-DL.HEVC.AAC-生肉搬运.mkv`, "Frieren", 2023, 1, 1},
		{`One.Punch.Man.S02E01.2019.JAPANESE.1080p.BluRay.x265.10bit.FLAC- VCB-Studio.mkv`, "One Punch Man", 2019, 2, 1},
		{`Steins.Gate.S01E01.2011.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-澄空学园.mkv`, "Steins Gate", 2011, 1, 1},
		{`Evangelion.3.0.1.0.Thrice.Upon.a.Time.2021.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.mkv`, "Evangelion 3 0 1 0 Thrice Upon a Time", 2021, 0, 0},
		{`Ten.to.Chi.to.S01E01.2017.JAPANESE.1080p.BluRay.x264.AAC-日史译组.mp4`, "Ten to Chi to", 2017, 1, 1},
		{`Bakemono.no.Ko.2015.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv`, "Bakemono no Ko", 2015, 0, 0},
		{`Omoide.no.Marnie.2014.JAPANESE.1080p.BluRay.x265.10bit.FLAC.mkv`, "Omoide no Marnie", 2014, 0, 0},
		{`Kaze.no.Tani.no.Naushika.1984.JAPANESE.2160p.UHD.BluRay.HEVC.LPCM.2.0.mkv`, "Kaze no Tani no Naushika", 1984, 0, 0},
		{`Tonari.no.Totoro.1988.JAPANESE.1080p.BluRay.x264.FLAC-宫崎骏合集.mkv`, "Tonari no Totoro", 1988, 0, 0},
		{`Majo.no.Takkyuubin.1989.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv`, "Majo no Takkyuubin", 1989, 0, 0},
		{`Mononoke.Hime.1997.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.mkv`, "Mononoke Hime", 1997, 0, 0},
		{`Howl.no.Moving.Castle.2004.JAPANESE.1080p.BluRay.x265.10bit.FLAC-盗贴不死.mkv`, "Howl no Moving Castle", 2004, 0, 0},
		{`Gake.no.Ue.no.Ponyo.2008.JAPANESE.1080p.BluRay.x264.AAC-猪猪字幕组.mp4`, "Gake no Ue no Ponyo", 2008, 0, 0},
		{`Karigurashi.no.Arrietty.2010.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv`, "Karigurashi no Arrietty", 2010, 0, 0},
		{`Kokuriko.zaka.kara.2011.JAPANESE.1080p.BluRay.x265.10bit.FLAC.mkv`, "Kokuriko zaka kara", 2011, 0, 0},
		{`Kaze.Tachinu.2013.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-诸神字幕组.mkv`, "Kaze Tachinu", 2013, 0, 0},
		{`Kaguya.hime.no.Monogatari.2013.JAPANESE.1080p.BluRay.x264.FLAC.mkv`, "Kaguya hime no Monogatari", 2013, 0, 0},
		{`Omoide.wa.Tooku.no.Sora.2014.JAPANESE.720p.WEB-DL.H264.AAC.mp4`, "Omoide wa Tooku no Sora", 2014, 0, 0},
		{`Shisha.no.Teikoku.2015.JAPANESE.1080p.BluRay.x265.10bit.DTS-HD.MA.5.1.mkv`, "Shisha no Teikoku", 2015, 0, 0},
		{`Kimi.to.Nami.no.Ni.nareru.2019.JAPANESE.1080p.BluRay.x264.AAC-动漫先锋.mkv`, "Kimi to Nami no Ni nareru", 2019, 0, 0},
		{`Sora.no.Aosa.wo.Shiru.Hito.yo.2019.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv`, "Sora no Aosa wo Shiru Hito yo", 2019, 0, 0},
		{`Josee.to.Tora.to.Sakana.tachi.2020.JAPANESE.1080p.BluRay.x265.10bit.FLAC.mkv`, "Josee to Tora to Sakana tachi", 2020, 0, 0},
		{`Eiga.Takagi.san.2021.JAPANESE.1080p.WEB-DL.H264.AAC.mp4`, "Eiga Takagi san", 2021, 0, 0},
		{`Gekijouban.Jujutsu.Kaisen.0.2021.JAPANESE.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos-4K动漫组.mkv`, "Gekijouban Jujutsu Kaisen 0", 2021, 0, 0},
		{`One.Piece.Film.Red.2022.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1-YF1D.mkv`, "One Piece Film Red", 2022, 0, 0},
		{`Slam.Dunk.2022.JAPANESE.1080p.WEB-DL.H265.AAC-生肉.mkv`, "Slam Dunk", 2022, 0, 0},
		{`Rurouni.Kenshin.Meiji.Kenkaku.Romantan.2023.JAPANESE.1080p.BluRay.x264.FLAC.mkv`, "Rurouni Kenshin Meiji Kenkaku Romantan", 2023, 0, 0},
		{`Shinkai.Makoto.Tanpenshuu.2016.JAPANESE.1080p.BluRay.x265.10bit.AAC-新海诚短篇集.mkv`, "Shinkai Makoto Tanpenshuu", 2016, 0, 0},
		{`Cross.Road.2014.JAPANESE.1080p.WEB-DL.H264.AAC.mp4`, "Cross Road", 2014, 0, 0},
		{`Dareka.no.Manazashi.2013.JAPANESE.1080p.BluRay.x264.FLAC.mkv`, "Dareka no Manazashi", 2013, 0, 0},
		{`Eiga.Chuunibyou.demo.Koi.ga.Shitai.Take.on.Me.2018.JAPANESE.1080p.BluRay.x264.DTS-HD.MA.5.1.mkv`, "Eiga Chuunibyou demo Koi ga Shitai Take on Me", 2018, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			got := ParseMediaName(tt.filename)
			if got.Title != tt.title || got.Year != tt.year || got.Season != tt.season || got.Episode != tt.episode {
				t.Fatalf("parsed title=%q year=%d season=%d episode=%d, want title=%q year=%d season=%d episode=%d",
					got.Title, got.Year, got.Season, got.Episode, tt.title, tt.year, tt.season, tt.episode)
			}
			match := &TMDBMatch{Title: tt.title, Year: tt.year}
			if tt.season > 0 || tt.episode > 0 {
				_ = FormatEpisodeFileName(match, got, filepath.Ext(tt.filename))
			} else {
				_ = FormatMovieFileName(match, got, filepath.Ext(tt.filename))
			}
		})
	}
}

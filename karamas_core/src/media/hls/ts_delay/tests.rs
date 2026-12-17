use super::*;
use crate::cast::Quality;
use crate::media::{
    hls::{playlist::VodPlaylist, ts},
    virtual_file::ReadPart,
};

// ac4621380 首片中的 PAT、PMT、音频和带 PCR 的视频包头，剩余负载用填充字节代替。
fn packet(header: &str) -> [u8; SIZE] {
    let mut packet = [0xff; SIZE];
    for (i, byte) in header.as_bytes().chunks_exact(2).enumerate() {
        packet[i] = u8::from_str_radix(std::str::from_utf8(byte).unwrap(), 16).unwrap();
    }
    packet
}

fn pat() -> [u8; SIZE] {
    packet("474000100000b00d0001c100000001f0002ab104b2")
}

fn pmt() -> [u8; SIZE] {
    packet("475000100002b0170001c10000e100f0001be100f0000fe101f0002f44b99b")
}

fn audio() -> [u8; SIZE] {
    packet("474101300140000001c00182808005210007d861")
}

fn video() -> [u8; SIZE] {
    packet("4741003007500000fc317e00000001e0000080c00a3100092905110007f0c5")
}

fn delay(ms: i32) -> TsDelay {
    TsDelay::new(&[audio(), pat(), pmt(), video()].concat(), ms).unwrap()
}

#[test]
fn signed_delay_only_changes_the_target_timestamps_and_preserves_pcr() {
    let original = [audio(), pat(), pmt(), video()].concat();
    let mut expected = original.clone();
    // 音频 PTS 126000 → 171000。
    expected[15..20].copy_from_slice(&[0x21, 0, 11, 0x37, 0xf1]);
    let mut late = original.clone();
    delay(500).rewrite(&mut late).unwrap();
    assert_eq!(late, expected);

    // 视频 PTS 136322 → 181322，DTS 129122 → 174122。自适应字段内的 PCR 原样保留。
    let mut early = original.clone();
    delay(-500).rewrite(&mut early).unwrap();
    let first = 3 * SIZE + 21;
    expected = original;
    expected[first..first + 10]
        .copy_from_slice(&[0x31, 0, 11, 0x88, 0x95, 0x11, 0, 11, 0x50, 0x55]);
    assert_eq!(early, expected);
}

#[test]
fn timestamps_wrap_at_33_bits_and_keep_marker_bits() {
    let mut packet = video();
    packet[21..31].copy_from_slice(&[0x3f, 255, 255, 255, 255, 0x1f, 255, 255, 255, 255]);
    delay(-500).rewrite(&mut packet).unwrap();
    // 2^33 - 1 + 45000 → 44999。
    assert_eq!(
        &packet[21..31],
        &[0x31, 0, 3, 0x5f, 0x8f, 0x11, 0, 3, 0x5f, 0x8f]
    );
}

#[test]
fn damaged_split_and_continuation_packets_are_not_partially_patched() {
    let mut split = video();
    split[4] = 171;
    split[176..].copy_from_slice(&video()[12..24]);
    let mut bad_dts = video();
    bad_dts[30] &= !1;
    let mut bad_adaptation = video();
    bad_adaptation[4] = 255;
    let mut continuation = video();
    continuation[1] &= !0x40;
    let mut bad_sync = video();
    bad_sync[0] = 0;
    let original = [split, bad_dts, bad_adaptation, continuation, bad_sync].concat();
    let mut actual = original.clone();
    delay(-500).rewrite(&mut actual).unwrap();
    assert_eq!(actual, original);
}

#[test]
fn another_audio_pid_rejects_the_segment_even_when_seeking_past_its_header() {
    // 同一个节目把音频从 0x101 切换到 0x117，表校验码有效。
    let changed = packet("475000100002b0170001c10000e100f0001be100f0000fe117f000361d9af9");
    let shift = delay(500);
    let mut next = [pat(), changed, audio()].concat();
    assert!(shift.check_prefix(&next).is_err());
    assert!(shift.rewrite(&mut audio()).is_err());
    assert!(delay(500).rewrite(&mut next).is_err());

    // 新会话应当按自己的 PMT 选择音轨，不能把 0x101 写死。
    let shift = TsDelay::new(&[pat(), changed].concat(), 500).unwrap();
    let mut other = audio();
    other[2] = 0x17;
    let mut pair = [audio(), other].concat();
    shift.rewrite(&mut pair).unwrap();
    assert_eq!(&pair[..SIZE], &audio());
    assert_eq!(&pair[SIZE + 15..SIZE + 20], &[0x21, 0, 11, 0x37, 0xf1]);
}

#[test]
fn partial_timestamps_and_cross_segment_ranges_match_full_output() {
    let vod = VodPlaylist::parse(
        "https://cdn.example/a/index.m3u8".parse().unwrap(),
        "#EXTM3U\n#EXTINF:4,\na.ts\n#EXTINF:5,\nb.ts\n#EXT-X-ENDLIST\n".into(),
        "https://cdn.example/".into(),
        Quality::P720,
    )
    .unwrap();
    let first = [pat(), pmt(), video()].concat();
    let second = [audio(), pat(), pmt(), video()].concat();
    let split = first.len() as u64;
    let sources = [Bytes::from(first), Bytes::from(second)];
    let (file, _) = ts::layout(vod.segments.as_ref().unwrap(), &[split, 4 * PACKET]).unwrap();
    for shift in [delay(500), delay(-500)] {
        let mut full = sources.concat();
        shift.rewrite(&mut full).unwrap();
        for wanted in [
            split - PACKET + 23..split + 17,
            split + 17..split + 19,
            split - PACKET + 25..split - PACKET + 28,
            0..file.len,
        ] {
            let mut bytes = Vec::new();
            for part in file.read_plan(wanted.clone()).unwrap() {
                let ReadPart::Source { source, range } = part else {
                    panic!("TS 不能添加文件头")
                };
                let read = aligned(&range);
                let input = sources[source].slice(read.start as usize..read.end as usize);
                bytes.extend_from_slice(&shift.crop(input, read.start, range).unwrap());
            }
            assert_eq!(
                &bytes[..],
                &full[wanted.start as usize..wanted.end as usize]
            );
        }
        assert_eq!(&sources[0][2 * SIZE..], &video());
        assert_eq!(&sources[1][..SIZE], &audio());
    }
}

//! 只处理完整的 188 字节 MPEG-TS 包。偏移以 90 kHz 为单位，PCR 保持原值。
use std::io;

pub(super) const SIZE: usize = 188;
const PTS_MASK: u64 = (1 << 33) - 1;

fn field(data: &[u8], index: usize) -> Option<u16> {
    Some(u16::from_be_bytes(
        data.get(index..index + 2)?.try_into().ok()?,
    ))
}

// 返回有负载的起始包的 PID 和负载位置，跳过自适应字段（包括 PCR、OPCR）。
fn start(packet: &[u8; SIZE]) -> Option<(u16, usize)> {
    if packet[0] != 0x47 || packet[1] & 0x80 != 0 || packet[3] & 0xc0 != 0 {
        return None;
    }
    let offset = match (packet[3] >> 4) & 3 {
        1 => 4,
        3 => {
            let length = packet[4] as usize;
            if length > 0 && packet[5] & 0x10 != 0 && length < 7 {
                return None;
            }
            5 + length
        }
        _ => return None,
    };
    (offset < SIZE).then_some((field(packet, 1)? & 0x1fff, offset))
}

// PSI 的 pointer_field 之后才是表头。只接受当前生效、完整且校验正确的单节表。
fn section(payload: &[u8], table: u8) -> Option<&[u8]> {
    let data = payload.get(1 + *payload.first()? as usize..)?;
    if data.first() != Some(&table) || data.get(1)? & 0x80 == 0 {
        return None;
    }
    let len = (field(data, 1)? & 0xfff) as usize + 3;
    let data = data.get(..len)?;
    if len < 12 || data[5] & 1 == 0 || data[6] != 0 || data[7] != 0 {
        return None;
    }
    let mut crc = u32::MAX;
    for &byte in data {
        crc ^= u32::from(byte) << 24;
        for _ in 0..8 {
            crc = (crc << 1)
                ^ if crc & 0x8000_0000 != 0 {
                    0x04c1_1db7
                } else {
                    0
                };
        }
    }
    (crc == 0).then_some(&data[..len - 4])
}

fn pat(payload: &[u8]) -> Option<(u16, u16)> {
    let data = section(payload, 0)?;
    let mut program = None;
    for entry in data[8..].chunks(4) {
        let number = field(entry, 0)?;
        if number == 0 {
            continue;
        }
        let pid = field(entry, 2)? & 0x1fff;
        if program.is_some() || pid == 0 || pid == 0x1fff {
            return None;
        }
        program = Some((number, pid));
    }
    program
}

#[derive(Debug, PartialEq, Eq)]
pub(super) struct Program {
    number: u16,
    pmt_pid: u16,
    audio: Vec<u16>,
    video: Vec<u16>,
}

fn pmt(payload: &[u8], pmt_pid: u16) -> Option<Program> {
    let data = section(payload, 2)?;
    let number = field(data, 3)?;
    let descriptors = (field(data, 10)? & 0xfff) as usize;
    let mut streams = data.get(12 + descriptors..)?;
    let mut audio = Vec::new();
    let mut video = Vec::new();
    while !streams.is_empty() {
        let pid = field(streams, 1)? & 0x1fff;
        let size = (field(streams, 3)? & 0xfff) as usize;
        if pid == 0 || pid == pmt_pid || pid == 0x1fff {
            return None;
        }
        match streams[0] {
            0x01 | 0x02 | 0x10 | 0x1b | 0x24 => video.push(pid),
            0x03 | 0x04 | 0x0f | 0x11 | 0x81 | 0x87 => audio.push(pid),
            _ => {}
        }
        streams = streams.get(5 + size..)?;
    }
    if audio.iter().any(|pid| video.contains(pid)) {
        return None;
    }
    audio.sort_unstable();
    video.sort_unstable();
    Some(Program {
        number,
        pmt_pid,
        audio,
        video,
    })
}

impl Program {
    pub(super) fn detect(prefix: &[u8]) -> Option<Self> {
        let mut program = None;
        for packet in prefix.as_chunks::<SIZE>().0 {
            if packet[1] & 0x40 == 0 {
                continue;
            }
            let Some((pid, pos)) = start(packet) else {
                continue;
            };
            if pid == 0 {
                program = pat(&packet[pos..]);
            } else if let Some((number, pmt_pid)) = program
                && pid == pmt_pid
            {
                let Some(found) = pmt(&packet[pos..], pid) else {
                    continue;
                };
                if found.number == number && !found.audio.is_empty() && !found.video.is_empty() {
                    return Some(found);
                }
            }
        }
        None
    }

    // 只把经过校验的表变化当成换轨，损坏的控制包按普通异常包处理。
    fn check_table(&self, pid: u16, payload: &[u8]) -> io::Result<bool> {
        let matches = if pid == 0 {
            pat(payload).map(|pair| pair == (self.number, self.pmt_pid))
        } else {
            pmt(payload, pid).map(|program| program == *self)
        };
        if matches == Some(false) {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "TS 音视频 PID 已变化，请重新播放",
            ));
        }
        Ok(matches.is_some())
    }

    pub(super) fn check_prefix(&self, prefix: &[u8]) -> io::Result<()> {
        for packet in prefix.as_chunks::<SIZE>().0 {
            if packet[1] & 0x40 != 0
                && let Some((pid, pos)) = start(packet)
                && (pid == 0 || pid == self.pmt_pid)
            {
                self.check_table(pid, &packet[pos..])?;
            }
        }
        Ok(())
    }

    /// false 表示包结构异常。所有字段检查通过后才写入，避免只改了一半的时间戳。
    pub(super) fn shift(
        &self,
        packet: &mut [u8; SIZE],
        audio: bool,
        ticks: u64,
    ) -> io::Result<bool> {
        if packet[0] != 0x47 || packet[1] & 0x80 != 0 {
            return Ok(false);
        }
        if packet[1] & 0x40 == 0 {
            return Ok(true);
        }
        let Some((pid, pos)) = start(packet) else {
            return Ok(false);
        };
        if pid == 0 || pid == self.pmt_pid {
            return self.check_table(pid, &packet[pos..]);
        }
        let targets = if audio { &self.audio } else { &self.video };
        if !targets.contains(&pid) {
            return Ok(true);
        }
        let pes = &mut packet[pos..];
        if pes.len() < 9 || !pes.starts_with(&[0, 0, 1]) || pes[6] & 0xf0 != 0x80 {
            return Ok(false);
        }
        if !matches!(pes[3], 0xbd | 0xfd)
            && !(if audio { 0xc0..=0xdf } else { 0xe0..=0xef }).contains(&pes[3])
        {
            return Ok(false);
        }
        let flags = pes[7] >> 6;
        let header = pes[8] as usize;
        let size = u16::from_be_bytes([pes[4], pes[5]]) as usize;
        if 9 + header > pes.len() || (size != 0 && size < 3 + header) {
            return Ok(false);
        }
        match flags {
            0 => return Ok(true),
            2 if header >= 5 => {}
            3 if header >= 10 => {}
            _ => return Ok(false),
        }
        let Some(pts) = timestamp(&pes[9..14], flags) else {
            return Ok(false);
        };
        if flags == 3 {
            let Some(dts) = timestamp(&pes[14..19], 1) else {
                return Ok(false);
            };
            if !audio {
                write_timestamp(&mut pes[14..19], dts + ticks);
            }
        }
        write_timestamp(&mut pes[9..14], pts + ticks);
        Ok(true)
    }
}

fn timestamp(data: &[u8], prefix: u8) -> Option<u64> {
    // PTS/DTS 的 33 位数值分成 3、15、15 位，三组的低位必须都是标记位 1。
    if data[0] >> 4 != prefix || data[0] & data[2] & data[4] & 1 == 0 {
        return None;
    }
    Some(
        (u64::from(data[0] & 14) << 29)
            | (u64::from(field(data, 1)? >> 1) << 15)
            | u64::from(field(data, 3)? >> 1),
    )
}

fn write_timestamp(data: &mut [u8], value: u64) {
    let value = value & PTS_MASK;
    data[0] = (data[0] & 0xf1) | (((value >> 30) as u8) << 1);
    data[1] = (value >> 22) as u8;
    data[2] = (value >> 14) as u8 | 1;
    data[3] = (value >> 7) as u8;
    data[4] = (value << 1) as u8 | 1;
}

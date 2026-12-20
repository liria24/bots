use std::collections::{HashMap, HashSet};

const UNK: &str = "<unk>";
const PAD: &str = "<pad>";
const BOS: &str = "<bos>";
const EOS: &str = "<eos>";
const SP: &str = "<sp>";
const PUNCTUATION: [&str; 3] = ["_", "?", "!"];
const MORA_END: [&str; 12] = ["a", "i", "u", "e", "o", "A", "I", "U", "E", "O", "N", "cl"];
const VOICELESS_ONSETS: [&str; 15] = [
    "k", "s", "t", "h", "p", "f", "sh", "ch", "ts", "ky", "hy", "py", "fy", "ty", "kw",
];
const FRICATIVES: [&str; 6] = ["s", "sh", "h", "f", "hy", "fy"];
const FINAL_MARKS: [&str; 4] = ["_", "?", "!", EOS];
const FALL: u8 = 3;
const PEAK: f32 = 0.99;

const ENDS: &str = "。．！？!?…";
const OPENING: &str = "「『（(【〈《“‘";
const CLOSING: &str = "」』）)】〉》\"'”’";
const SHORTER_SEPS: [char; 7] = ['、', '，', ',', '；', ';', '：', ':'];

pub struct Frontend {
    id: HashMap<String, usize>,
    phones: HashSet<String>,
    unk_id: usize,
}

impl Frontend {
    pub fn new(symbols: &[String]) -> Result<Self, String> {
        let mut id = HashMap::with_capacity(symbols.len());
        for (idx, s) in symbols.iter().enumerate() {
            id.insert(s.clone(), idx);
        }
        let unk_id = *id.get(UNK).ok_or_else(|| "model symbol table lacks <unk>".to_owned())?;
        let mut specials: HashSet<&str> = [PAD, BOS, EOS, SP, UNK].into_iter().collect();
        for p in PUNCTUATION {
            specials.insert(p);
        }
        let phones: HashSet<String> = symbols
            .iter()
            .filter(|s| !specials.contains(s.as_str()))
            .cloned()
            .collect();
        Ok(Self { id, phones, unk_id })
    }

    pub fn from_layer1(&self, layer_symbols: &[String], pitch: &[u8], pitch_values: usize) -> Option<(Vec<usize>, Vec<usize>)> {
        if layer_symbols.is_empty() || layer_symbols.len() != pitch.len() {
            return None;
        }
        if layer_symbols[0] != BOS || layer_symbols[layer_symbols.len() - 1] != EOS {
            return None;
        }
        if pitch.iter().any(|&v| v > FALL) {
            return None;
        }
        let named: Vec<&str> = layer_symbols
            .iter()
            .map(|s| if self.id.contains_key(s) { s.as_str() } else { UNK })
            .collect();
        if !named.iter().any(|&s| s == UNK || self.phones.contains(s)) {
            return None;
        }
        let devoiced = self.devoice(&named, pitch);
        let ids: Vec<usize> = devoiced
            .iter()
            .map(|s| *self.id.get(s.as_str()).unwrap_or(&self.unk_id))
            .collect();
        let stress: Vec<usize> = if pitch_values == 4 {
            pitch.iter().map(|&v| usize::from(v)).collect()
        } else {
            pitch.iter().map(|&v| if v == FALL { 2 } else { usize::from(v) }).collect()
        };
        Some((ids, stress))
    }

    // Rule devoice-v2 ported from chibi-runtime js/frontend.js.
    fn devoice(&self, symbols: &[&str], stress: &[u8]) -> Vec<String> {
        struct Mora<'a> {
            onset: Vec<&'a str>,
            end: usize,
            pitch: u8,
            after: &'a str,
        }

        let mut morae: Vec<Mora<'_>> = Vec::new();
        let mut onset: Vec<&str> = Vec::new();
        for (i, &s) in symbols.iter().enumerate() {
            if s == SP || s == EOS || PUNCTUATION.contains(&s) {
                if let Some(last) = morae.last_mut()
                    && (last.after.is_empty() || last.after == SP)
                {
                    last.after = s;
                }
                continue;
            }
            if MORA_END.contains(&s) {
                morae.push(Mora {
                    onset: std::mem::take(&mut onset),
                    end: i,
                    pitch: stress[i],
                    after: "",
                });
            } else if self.phones.contains(s) {
                onset.push(s);
            }
        }

        let mut out: Vec<String> = symbols.iter().map(|&s| s.to_owned()).collect();
        let mut done = vec![false; morae.len()];

        let candidate = |m: &Mora<'_>| -> bool {
            (out[m.end] == "i" || out[m.end] == "u")
                && m.onset.last().is_some_and(|o| VOICELESS_ONSETS.contains(o))
        };
        let can_go = |k: usize| -> bool {
            let m = &morae[k];
            if FINAL_MARKS.contains(&m.after) || k + 1 == morae.len() {
                return m.onset.last() == Some(&"s") && out[m.end] == "u";
            }
            let next = &morae[k + 1];
            m.pitch != FALL
                && symbols[next.end] != "cl"
                && next.onset.first().is_some_and(|o| VOICELESS_ONSETS.contains(o))
        };

        let mut k = 0;
        while k < morae.len() {
            if !candidate(&morae[k]) || (k > 0 && done[k - 1]) || !can_go(k) {
                k += 1;
                continue;
            }
            if k + 1 < morae.len() {
                let next = &morae[k + 1];
                if !FINAL_MARKS.contains(&morae[k].after)
                    && next.onset.first().is_some_and(|o| FRICATIVES.contains(o))
                    && candidate(next)
                    && can_go(k + 1)
                {
                    done[k + 1] = true;
                    k += 2;
                    continue;
                }
            }
            done[k] = true;
            k += 1;
        }

        for (m, &d) in morae.iter().zip(&done) {
            if d {
                out[m.end] = out[m.end].to_ascii_uppercase();
            }
        }
        out
    }
}

fn is_decimal_digit(c: char) -> bool {
    c.is_ascii_digit() || ('０'..='９').contains(&c)
}

fn is_space_or_bom(c: char) -> bool {
    c.is_whitespace() || c == '\u{FEFF}'
}

fn collapse_space_trim(line: &str) -> String {
    let mut out = String::with_capacity(line.len());
    let mut in_space = false;
    for c in line.chars() {
        if is_space_or_bom(c) {
            if !out.is_empty() {
                in_space = true;
            }
        } else {
            if in_space {
                out.push(' ');
                in_space = false;
            }
            out.push(c);
        }
    }
    out
}

pub fn sentences(text: &str) -> Vec<String> {
    let mut parts: Vec<String> = Vec::new();
    for line in text.split(['\r', '\n']) {
        let chars: Vec<char> = collapse_space_trim(line).chars().collect();
        let mut current = String::new();
        let mut depth = 0usize;
        let mut ended = false;
        for (i, &ch) in chars.iter().enumerate() {
            if ended && (CLOSING.contains(ch) || ENDS.contains(ch)) {
                if let Some(last) = parts.last_mut() {
                    last.push(ch);
                }
                continue;
            }
            ended = false;
            current.push(ch);
            if OPENING.contains(ch) {
                depth += 1;
            } else if CLOSING.contains(ch) && depth > 0 {
                depth -= 1;
            } else if ENDS.contains(ch) && depth == 0 {
                let decimal_point = ch == '．'
                    && i > 0
                    && i + 1 < chars.len()
                    && is_decimal_digit(chars[i - 1])
                    && is_decimal_digit(chars[i + 1]);
                if !decimal_point {
                    parts.push(std::mem::take(&mut current));
                    ended = true;
                }
            }
        }
        if !current.trim().is_empty() {
            parts.push(current);
        }
    }

    let mut merged: Vec<String> = Vec::new();
    for part in parts {
        let has_alnum = part.chars().any(char::is_alphanumeric);
        if !merged.is_empty() && !has_alnum {
            if let Some(last) = merged.last_mut() {
                last.push_str(&part);
            }
        } else {
            merged.push(part);
        }
    }
    merged
        .into_iter()
        .filter(|part| part.chars().any(char::is_alphanumeric))
        .map(|part| part.trim().to_owned())
        .collect()
}

pub fn finished(text: &str) -> String {
    let body = text.trim_end_matches(is_space_or_bom);
    if body.is_empty() {
        return text.to_owned();
    }
    let trimmed = body.trim_end_matches(|c| CLOSING.contains(c));
    if let Some(last) = trimmed.chars().next_back()
        && (ENDS.contains(last) || last == '、' || last == '，' || last == ',')
    {
        return text.to_owned();
    }
    let mut out = String::with_capacity(body.len() + '。'.len_utf8());
    out.push_str(body);
    out.push('。');
    out
}

pub fn shorter(text: &str) -> Vec<String> {
    let mut pieces: Vec<String> = Vec::new();
    let mut cur = String::new();
    for c in text.chars() {
        cur.push(c);
        if SHORTER_SEPS.contains(&c) {
            pieces.push(std::mem::take(&mut cur));
        }
    }
    if !cur.is_empty() {
        pieces.push(cur);
    }
    if pieces.len() > 1 {
        return pieces;
    }
    let chars: Vec<char> = text.chars().collect();
    if chars.len() < 2 {
        return Vec::new();
    }
    let half = chars.len().div_ceil(2);
    vec![chars[..half].iter().collect(), chars[half..].iter().collect()]
}

pub fn limit_peak(audio: &mut [f32]) {
    let mut loudest = 0.0f32;
    for &v in audio.iter() {
        let a = v.abs();
        if a > loudest {
            loudest = a;
        }
    }
    if loudest > PEAK {
        let scale = PEAK / loudest;
        for v in audio.iter_mut() {
            *v *= scale;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn test_symbols() -> Vec<String> {
        [
            "<pad>", "<bos>", "<eos>", "<sp>", "<unk>", "_", "?", "!", "a", "i", "u", "e", "o", "A", "I", "U", "E", "O",
            "k", "s", "t", "h", "p", "f", "m", "d", "n", "r", "sh", "ch", "ts", "ky", "N", "cl",
        ]
        .into_iter()
        .map(str::to_owned)
        .collect()
    }

    #[test]
    fn sentences_handles_brackets_decimal_and_trailing_marks() {
        assert_eq!(sentences("「行こう！」と言った。"), vec!["「行こう！」と言った。"]);
        assert_eq!(sentences("価格は１．５倍です。次です！？"), vec!["価格は１．５倍です。", "次です！？"]);
        assert_eq!(sentences("一行目\n二行目。"), vec!["一行目", "二行目。"]);
        assert_eq!(sentences("テスト。…"), vec!["テスト。…"]);
    }

    #[test]
    fn finished_appends_period_only_when_needed() {
        assert_eq!(finished("こんにちは"), "こんにちは。");
        assert_eq!(finished("「こんにちは」"), "「こんにちは」。");
        assert_eq!(finished("こんにちは！"), "こんにちは！");
        assert_eq!(finished("こんにちは、"), "こんにちは、");
        assert_eq!(finished("そう？"), "そう？");
    }

    #[test]
    fn shorter_splits_on_punctuation_then_halves() {
        assert_eq!(shorter("今日は、晴れです。"), vec!["今日は、", "晴れです。"]);
        assert_eq!(shorter("あいうえお"), vec!["あいう", "えお"]);
        assert!(shorter("あ").is_empty());
    }

    #[test]
    fn devoice_v2_final_su_and_fricative_lookahead() {
        let fe = Frontend::new(&test_symbols()).unwrap();
        // デス -> d e s U (final su devoices)
        let layer: Vec<String> = ["<bos>", "d", "e", "s", "u", "<eos>"].into_iter().map(str::to_owned).collect();
        let (ids, stress) = fe.from_layer1(&layer, &[0, 2, 2, 1, 1, 0], 4).unwrap();
        assert_eq!(stress, vec![0, 2, 2, 1, 1, 0]);
        let syms = test_symbols();
        let out: Vec<&str> = ids.iter().map(|&i| syms[i].as_str()).collect();
        assert_eq!(out, vec!["<bos>", "d", "e", "s", "U", "<eos>"]);

        // 3-level pitch folds FALL (3) to HIGH (2) while keeping devoice-v2 intact
        let layer2: Vec<String> = ["<bos>", "k", "i", "k", "u", "<eos>"].into_iter().map(str::to_owned).collect();
        let (ids2, stress2) = fe.from_layer1(&layer2, &[0, 3, 3, 1, 1, 0], 3).unwrap();
        assert_eq!(stress2, vec![0, 2, 2, 1, 1, 0]);
        let out2: Vec<&str> = ids2.iter().map(|&i| syms[i].as_str()).collect();
        // Pitch FALL blocks devoicing of k i before k u
        assert_eq!(out2, vec!["<bos>", "k", "i", "k", "u", "<eos>"]);

        // Unknown symbol becomes <unk>
        let layer3: Vec<String> = ["<bos>", "zzz", "a", "<eos>"].into_iter().map(str::to_owned).collect();
        let (ids3, _) = fe.from_layer1(&layer3, &[0, 1, 2, 0], 4).unwrap();
        assert_eq!(syms[ids3[1]], "<unk>");
    }

    #[test]
    fn limit_peak_scales_above_threshold_only() {
        let mut quiet = vec![0.2, -0.5, 0.8];
        limit_peak(&mut quiet);
        assert_eq!(quiet, vec![0.2, -0.5, 0.8]);

        let mut loud = vec![0.0, 2.0, -1.0];
        limit_peak(&mut loud);
        assert!((loud[1] - PEAK).abs() < 1e-6);
        assert!((loud[2] + PEAK * 0.5).abs() < 1e-6);
    }
}

//! Financial intelligence: robust outlier detection (modified z-score via MAD).
fn median(v: &[f64]) -> f64 {
    let mut s = v.to_vec();
    s.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
    match s.len() {
        0 => 0.0,
        n if n % 2 == 1 => s[n / 2],
        n => (s[n / 2 - 1] + s[n / 2]) / 2.0,
    }
}

/// Indices of values whose robust z-score exceeds `threshold` (3.5 is conventional).
pub fn outliers(values: &[i64], threshold: f64) -> Vec<usize> {
    if values.len() < 3 {
        return vec![];
    }
    let v: Vec<f64> = values.iter().map(|x| *x as f64).collect();
    let med = median(&v);
    let dev: Vec<f64> = v.iter().map(|x| (x - med).abs()).collect();
    let mad = median(&dev);
    let scale = if mad > 0.0 { mad / 0.6745 } else { dev.iter().sum::<f64>() / dev.len() as f64 * 1.2533 };
    if scale == 0.0 {
        return vec![];
    }
    dev.iter().enumerate().filter(|(_, d)| **d / scale > threshold).map(|(i, _)| i).collect()
}

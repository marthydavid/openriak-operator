#!/usr/bin/env python3
"""Draw the plain-versus-TLS Erlang distribution comparison charts for the docs.

    hack/dist-tls-report.py RESULTS_JSON OUT_DIR

RESULTS_JSON holds one object per suite with a "plain" and a "tls" entry (see
docs/assets/dist-tls/results.json for the exact shape). For every chart it writes NAME-light.svg and
NAME-dark.svg (the docs use Material's `#only-light` / `#only-dark` image suffixes) and numbers.json with
the computed differences quoted in the text. Standard library only, so the output is reproducible.

Charts:
  diff        change of every metric with TLS on, as a percentage of the plain run (the "diff chart")
  scale       time until clusters, buckets and users were Ready
  stress      stress throughput and put/get p99 latency per cluster
  bench       Basho Bench throughput and client latency
  soak        soak throughput, p99 latency, error rate and memory
"""
import html
import json
import os
import statistics
import sys

W, ML, MR, MT, MB = 860, 70, 24, 58, 56
FONT = "system-ui, -apple-system, 'Segoe UI', Roboto, sans-serif"
PALETTES = {
    "light": {"fg": "#1f2328", "muted": "#656d76", "grid": "#d8dee4", "bg": "#ffffff",
              "plain": "#0969da", "tls": "#bf8700", "good": "#1a7f37", "bad": "#cf222e", "flat": "#8c959f"},
    "dark": {"fg": "#e6edf3", "muted": "#8b949e", "grid": "#30363d", "bg": "#0d1117",
             "plain": "#58a6ff", "tls": "#d29922", "good": "#3fb950", "bad": "#ff7b72", "flat": "#8b949e"},
}
# A change smaller than this (percent) is drawn as noise, not as better or worse.
NOISE = 5.0
CAP = 40.0


def esc(s):
    return html.escape(str(s), quote=True)


def fmt(v):
    if v is None:
        return "n/a"
    if abs(v) >= 1000:
        return f"{v:,.0f}"
    if abs(v) >= 100:
        return f"{v:.0f}"
    if abs(v) >= 10:
        return f"{v:.1f}"
    return f"{v:.2f}"


def pct(plain, tls):
    """Change of tls relative to plain, in percent. None if it cannot be computed."""
    if plain in (None, 0) or tls is None:
        return None
    return (tls - plain) / plain * 100.0


class Svg:
    def __init__(self, theme, height, title, subtitle=""):
        self.p, self.h, self.parts = PALETTES[theme], height, []
        self.parts.append(f'<rect width="{W}" height="{height}" fill="{self.p["bg"]}"/>')
        self.text(ML, 26, title, 17, "600")
        if subtitle:
            self.text(ML, 44, subtitle, 12, "400", self.p["muted"])

    def text(self, x, y, s, size=12, weight="400", fill=None, anchor="start"):
        self.parts.append(f'<text x="{x:.1f}" y="{y:.1f}" font-size="{size}" font-weight="{weight}" '
                          f'fill="{fill or self.p["fg"]}" text-anchor="{anchor}">{esc(s)}</text>')

    def rect(self, x, y, w, h, fill, rx=2):
        self.parts.append(f'<rect x="{x:.1f}" y="{y:.1f}" width="{max(w, 0):.1f}" height="{max(h, 0):.1f}" '
                          f'rx="{rx}" fill="{fill}"/>')

    def line(self, x1, y1, x2, y2, stroke=None, dash=False):
        d = ' stroke-dasharray="3 3"' if dash else ""
        self.parts.append(f'<line x1="{x1:.1f}" y1="{y1:.1f}" x2="{x2:.1f}" y2="{y2:.1f}" '
                          f'stroke="{stroke or self.p["grid"]}" stroke-width="1"{d}/>')

    def legend(self, items, y=44):
        x = W - MR
        for label, color in reversed(items):
            x -= 8 + 7 * len(label)
            self.text(x + 14, y, label, 12, "400", self.p["muted"])
            self.rect(x, y - 10, 10, 10, color)
            x -= 16

    def render(self):
        return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {W} {self.h}" width="{W}" '
                f'height="{self.h}" font-family="{FONT}" role="img">' + "".join(self.parts) + "</svg>\n")


def grouped(theme, title, subtitle, groups):
    """Small multiples: one pair of bars per metric, plain beside TLS, each on its own scale.

    groups: list of (label, plain, tls, higher_is_better). The percent change under each pair is green when
    it is an improvement, red when it is a regression and grey inside the noise band."""
    height = 300
    s = Svg(theme, height, title, subtitle)
    p = s.p
    s.legend([("plain distribution", p["plain"]), ("distribution over TLS", p["tls"])])
    x0, x1, y0, y1 = ML - 30, W - MR, MT + 22, height - MB
    slot = (x1 - x0) / max(len(groups), 1)
    bw = min(46, slot / 3.2)
    s.line(x0, y1, x1, y1, p["fg"])
    for i, (label, a, b, higher_better) in enumerate(groups):
        cx = x0 + slot * (i + 0.5)
        top = max([v for v in (a, b) if v is not None] + [1e-9]) * 1.15
        for j, (v, color) in enumerate(((a, p["plain"]), (b, p["tls"]))):
            if v is None:
                continue
            bx = cx - bw - 2 + j * (bw + 4)
            bh = (y1 - y0) * v / top
            s.rect(bx, y1 - bh, bw, bh, color)
            s.text(bx + bw / 2, y1 - bh - 5, fmt(v), 11, "400", p["fg"], "middle")
        d = pct(a, b)
        if d is not None:
            better = (d >= 0) == higher_better
            color = p["flat"] if abs(d) < NOISE else (p["good"] if better else p["bad"])
            s.text(cx, y1 + 34, f"{d:+.1f} %", 12, "600", color, "middle")
        s.text(cx, y1 + 17, label, 12, "400", p["fg"], "middle")
    return s.render()


def diff_chart(theme, rows):
    """Diverging horizontal bars: change with TLS in percent of the plain run."""
    rh = 26
    height = MT + 24 + rh * len(rows) + 46
    s = Svg(theme, height, "Distribution over TLS versus plain distribution: change per metric",
            f"Percent change of the TLS run against the plain run; changes under {NOISE:g} % count as noise")
    p = s.p
    # The axis spans the largest change but never more than CAP percent: a bigger bar is clipped (marked
    # with an arrow) and keeps its true value in the label, so one outlier cannot flatten the rest.
    span = min(max(max(abs(r["change"]) for r in rows if r["change"] is not None) * 1.15, 10.0), CAP)
    lx, x0, x1 = ML + 170, ML + 170, W - MR - 70
    zero = (x0 + x1) / 2
    scale = (x1 - x0) / 2 / span
    s.legend([("better", p["good"]), ("noise", p["flat"]), ("worse", p["bad"])])
    s.line(zero, MT + 12, zero, height - 40, p["fg"])
    for tick in (-span, -span / 2, span / 2, span):
        x = zero + tick * scale
        s.line(x, MT + 12, x, height - 40, dash=True)
        s.text(x, height - 24, f"{tick:+.0f} %", 11, "400", p["muted"], "middle")
    s.text(zero, height - 24, "0", 11, "400", p["muted"], "middle")
    for i, r in enumerate(rows):
        y = MT + 24 + rh * i
        s.text(lx - 10, y + 13, r["label"], 12, "400", p["fg"], "end")
        c = r["change"]
        if c is None:
            s.text(zero + 6, y + 13, "n/a", 11, "400", p["muted"])
            continue
        better = (c >= 0) == r["higher_better"]
        color = p["flat"] if abs(c) < NOISE else (p["good"] if better else p["bad"])
        clipped = abs(c) > span
        w = min(abs(c), span) * scale
        s.rect(zero if c >= 0 else zero - w, y + 3, max(w, 1.5), 16, color)
        if clipped:
            s.text(zero + w - 6 if c >= 0 else zero - w + 6, y + 15, "»" if c >= 0 else "«", 12, "700",
                   p["bg"], "end" if c >= 0 else "start")
        # Positive changes are labelled at the end of the bar; negative ones beside the axis, clear of
        # the row labels on the left.
        if c >= 0:
            s.text(zero + w + 6, y + 15, f"{c:+.1f} %", 11, "600", color, "start")
        else:
            s.text(zero + 6, y + 15, f"{c:+.1f} %", 11, "600", color, "start")
    return s.render()


def load(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def mean(v):
    return statistics.fmean(v) if v else None


def metric_rows(r):
    """Every (label, plain, tls, higher_is_better, unit) that feeds the diff chart."""
    rows = []

    def add(label, a, b, higher_better, unit=""):
        rows.append({"label": label, "plain": a, "tls": b, "unit": unit,
                     "higher_better": higher_better, "change": pct(a, b)})

    sc = r.get("scale")
    if sc:
        add("scale: clusters Ready", sc["plain"]["clusters_ready_s"], sc["tls"]["clusters_ready_s"], False, "s")
        add("scale: buckets Ready", sc["plain"]["buckets_ready_s"], sc["tls"]["buckets_ready_s"], False, "s")
        add("scale: users Ready", sc["plain"]["users_ready_s"], sc["tls"]["users_ready_s"], False, "s")
    ex = r.get("external")
    if ex:
        add("external CA: all Ready", ex["plain"]["total_ready_s"], ex["tls"]["total_ready_s"], False, "s")
    st = r.get("stress")
    if st:
        add("stress: throughput", mean(st["plain"]["ops_s"]), mean(st["tls"]["ops_s"]), True, "ops/s")
        add("stress: put p99", mean(st["plain"]["put_p99_ms"]), mean(st["tls"]["put_p99_ms"]), False, "ms")
        add("stress: get p99", mean(st["plain"]["get_p99_ms"]), mean(st["tls"]["get_p99_ms"]), False, "ms")
    be = r.get("bench")
    if be:
        add("Basho Bench: throughput", be["plain"]["avg_ops_s"], be["tls"]["avg_ops_s"], True, "ops/s")
        add("Basho Bench: p99 latency", be["plain"]["p99_ms"], be["tls"]["p99_ms"], False, "ms")
        add("Basho Bench: error rate", be["plain"]["error_pct"], be["tls"]["error_pct"], False, "%")
    so = r.get("soak")
    if so:
        add("soak: throughput", so["plain"]["avg_ops_s"], so["tls"]["avg_ops_s"], True, "ops/s")
        add("soak: p99 latency", so["plain"]["p99_ms"], so["tls"]["p99_ms"], False, "ms")
        add("soak: Riak memory", so["plain"]["mem_peak_gib"], so["tls"]["mem_peak_gib"], False, "GiB")
        add("soak: error rate", so["plain"]["error_pct"], so["tls"]["error_pct"], False, "%")
    return rows


def main(argv):
    if len(argv) != 3:
        print(__doc__)
        return 2
    r, out = load(argv[1]), argv[2]
    os.makedirs(out, exist_ok=True)
    rows = metric_rows(r)
    charts = {}
    for theme in PALETTES:
        charts[f"diff-{theme}"] = diff_chart(theme, [x for x in rows if x["change"] is not None] or rows)
        if r.get("scale"):
            sc = r["scale"]
            g = [("clusters Ready (s)", sc["plain"]["clusters_ready_s"], sc["tls"]["clusters_ready_s"], False),
                 ("buckets Ready (s)", sc["plain"]["buckets_ready_s"], sc["tls"]["buckets_ready_s"], False),
                 ("users Ready (s)", sc["plain"]["users_ready_s"], sc["tls"]["users_ready_s"], False)]
            if r.get("external"):
                g.append(("external CA: all Ready (s)", r["external"]["plain"]["total_ready_s"],
                          r["external"]["tls"]["total_ready_s"], False))
            charts[f"scale-{theme}"] = grouped(
                theme, "Convergence time", "3 clusters x 3 nodes; lower is better", g)
        if r.get("stress"):
            st = r["stress"]
            g = [("throughput (ops/s)", mean(st["plain"]["ops_s"]), mean(st["tls"]["ops_s"]), True),
                 ("put p99 (ms)", mean(st["plain"]["put_p99_ms"]), mean(st["tls"]["put_p99_ms"]), False),
                 ("get p99 (ms)", mean(st["plain"]["get_p99_ms"]), mean(st["tls"]["get_p99_ms"]), False)]
            charts[f"stress-{theme}"] = grouped(
                theme, "Stress test", "mean over 3 clusters; 2 clients x 16 threads each", g)
        if r.get("bench"):
            be = r["bench"]
            g = [("throughput (ops/s)", be["plain"]["avg_ops_s"], be["tls"]["avg_ops_s"], True),
                 ("p99 latency (ms)", be["plain"]["p99_ms"], be["tls"]["p99_ms"], False),
                 ("error rate (%)", be["plain"]["error_pct"], be["tls"]["error_pct"], False)]
            charts[f"bench-{theme}"] = grouped(
                theme, "Basho Bench", "10 mTLS clients, 128 KiB objects, 28 minutes", g)
        if r.get("soak"):
            so = r["soak"]
            g = [("throughput (ops/s)", so["plain"]["avg_ops_s"], so["tls"]["avg_ops_s"], True),
                 ("p99 latency (ms)", so["plain"]["p99_ms"], so["tls"]["p99_ms"], False),
                 ("error rate (%)", so["plain"]["error_pct"], so["tls"]["error_pct"], False),
                 ("Riak memory peak (GiB)", so["plain"]["mem_peak_gib"], so["tls"]["mem_peak_gib"], False)]
            charts[f"soak-{theme}"] = grouped(
                theme, "Soak test", "600 ops/s, 128 KiB objects, 3 nodes", g)
    for name, svg in charts.items():
        with open(os.path.join(out, name + ".svg"), "w", encoding="utf-8") as f:
            f.write(svg)
    with open(os.path.join(out, "numbers.json"), "w", encoding="utf-8") as f:
        json.dump(rows, f, indent=2)
        f.write("\n")
    print(f"wrote {len(charts)} charts and numbers.json to {out}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

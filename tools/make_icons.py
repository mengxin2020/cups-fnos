#!/usr/bin/env python3
"""生成应用图标（纯标准库，无第三方依赖）。"""
import math
import os
import struct
import zlib

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def lerp(a, b, t):
    return int(a + (b - a) * t)


def rounded(x, y, w, h, r, px, py):
    cx = min(max(x + r, px), x + w - r)
    cy = min(max(y + r, py), y + h - r)
    return (px - cx) ** 2 + (py - cy) ** 2 <= r * r or (
        x + r <= px <= x + w - r and y <= py <= y + h
    ) or (y + r <= py <= y + h - r and x <= px <= x + w)


def make(size):
    s = size
    # 背景：左上青绿 -> 右下深蓝的柔和渐变
    bg = [[(0, 0, 0, 0) for _ in range(s)] for _ in range(s)]
    pad = int(s * 0.02)
    radius = int(s * 0.22)
    for y in range(s):
        for x in range(s):
            if not rounded(pad, pad, s - 2 * pad, s - 2 * pad, radius, x, y):
                continue
            t = (x + y) / (2 * s)
            bg[y][x] = (
                lerp(18, 37, t),
                lerp(178, 99, t),
                lerp(168, 235, t),
                255,
            )

    def rect(x0, y0, x1, y1, color):
        for y in range(max(0, int(y0)), min(s, int(y1))):
            for x in range(max(0, int(x0)), min(s, int(x1))):
                bg[y][x] = color

    def rrect(x0, y0, x1, y1, r, color):
        for y in range(max(0, int(y0)), min(s, int(y1))):
            for x in range(max(0, int(x0)), min(s, int(x1))):
                if rounded(x0, y0, x1 - x0, y1 - y0, r, x, y):
                    bg[y][x] = color

    white = (255, 255, 255, 255)
    soft = (226, 250, 246, 255)
    dark = (13, 92, 105, 255)

    # 纸
    rrect(s * .31, s * .20, s * .69, s * .47, s * .035, white)
    # 机身
    rrect(s * .21, s * .43, s * .79, s * .71, s * .055, white)
    # 出纸口
    rect(s * .29, s * .60, s * .71, s * .665, soft)
    # 出纸
    rect(s * .34, s * .665, s * .66, s * .745, soft)
    # 状态灯
    cx, cy, r = s * .70, s * .52, s * .026
    for y in range(int(cy - r), int(cy + r) + 1):
        for x in range(int(cx - r), int(cx + r) + 1):
            if (x - cx) ** 2 + (y - cy) ** 2 <= r * r:
                bg[y][x] = dark
    # 底部阴影
    rrect(s * .30, s * .80, s * .70, s * .835, s * .012, soft)

    raw = b"".join(b"\x00" + bytes(v for px in row for v in px) for row in bg)

    def chunk(tag, data):
        return (struct.pack(">I", len(data)) + tag + data +
                struct.pack(">I", zlib.crc32(tag + data) & 0xffffffff))

    ihdr = struct.pack(">IIBBBBB", s, s, 8, 6, 0, 0, 0)
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", ihdr) +
            chunk(b"IDAT", zlib.compress(raw, 9)) + chunk(b"IEND", b""))


for sz, name in [(64, "ICON.PNG"), (256, "ICON_256.PNG")]:
    path = os.path.join(ROOT, name)
    with open(path, "wb") as f:
        f.write(make(sz))
    print("生成", path)

ui = os.path.join(ROOT, "app", "ui", "images")
os.makedirs(ui, exist_ok=True)
for sz, name in [(64, "icon_64.png"), (256, "icon_256.png")]:
    path = os.path.join(ui, name)
    with open(path, "wb") as f:
        f.write(make(sz))
    print("生成", path)

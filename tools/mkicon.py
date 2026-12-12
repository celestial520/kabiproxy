# -*- coding: utf-8 -*-
"""从官方卡比兽图生成托盘 / exe 图标。

流程：白底灌水透明 → 去白边 → 裁到内容 → 居中正方形 → 每个尺寸单独
缩放并加 1~5px 深色描边（小图标在浅色背景上也能看清）→ 打包多尺寸 ICO。

用法：python tools/mkicon.py [源图路径]
产物：snorlax_on.ico / snorlax_off.ico / app.ico 以及 docs/ 下的预览图。
"""
import os
import sys

from PIL import Image, ImageDraw, ImageFilter

SIZES = [16, 20, 24, 32, 40, 48, 64, 128, 256]
OUTLINE = (22, 44, 72)        # 描边深藏青，跟卡比兽身上的线条同色系
OUTLINE_OFF = (72, 72, 74)    # 灰色状态用的描边


def strip_white(path, thresh=42):
    """去掉白底：从四角灌水，再把贴着透明区的近白像素清掉（消白边）。"""
    img = Image.open(path).convert("RGBA")
    w, h = img.size
    for xy in ((0, 0), (w - 1, 0), (0, h - 1), (w - 1, h - 1)):
        ImageDraw.floodfill(img, xy, (0, 0, 0, 0), thresh=thresh)

    px = img.load()
    to_clear = []
    for y in range(h):
        for x in range(w):
            r, g, b, a = px[x, y]
            if a == 0 or not (r > 232 and g > 232 and b > 232):
                continue
            for dx, dy in ((1, 0), (-1, 0), (0, 1), (0, -1)):
                nx, ny = x + dx, y + dy
                if 0 <= nx < w and 0 <= ny < h and px[nx, ny][3] == 0:
                    to_clear.append((x, y))
                    break

    for x, y in to_clear:
        px[x, y] = (0, 0, 0, 0)

    box = img.getbbox()
    if box:
        img = img.crop(box)

    # 居中放进正方形画布，留 2.5% 边距
    side = max(img.size)
    pad = int(side * 0.025)
    canvas = Image.new("RGBA", (side + pad * 2, side + pad * 2), (0, 0, 0, 0))
    canvas.alpha_composite(img, ((canvas.width - img.width) // 2,
                                 (canvas.height - img.height) // 2))

    # 腐蚀 1px：JPEG 边缘有一圈发白的亮晕，先削掉，描边会补回轮廓
    a = canvas.getchannel("A").filter(ImageFilter.MinFilter(3))
    canvas.putalpha(a)
    return canvas


def to_gray(img):
    """停用状态：去色，保留透明通道。"""
    rgb = img.convert("RGB")
    lum = rgb.convert("L")
    g = Image.merge("RGB", (lum, lum, lum))
    out = g.convert("RGBA")
    out.putalpha(img.getchannel("A"))
    return out


def with_outline(img, px, color):
    """沿 alpha 外扩 px 像素填深色，形成一圈描边。"""
    k = max(3, int(px) * 2 + 1)
    m = img.getchannel("A").filter(ImageFilter.MaxFilter(k))
    layer = Image.new("RGBA", img.size, color + (0,))
    layer.putalpha(m)
    layer.alpha_composite(img)
    return layer


def render(base, s, gray=False, ss=2):
    """ss=2：先按两倍尺寸画描边再缩回，避免小尺寸描边出现台阶。"""
    src = to_gray(base) if gray else base
    f = src.resize((s * ss, s * ss), Image.LANCZOS)
    px = max(1, round(s * 0.02)) * ss
    f = with_outline(f, px, OUTLINE_OFF if gray else OUTLINE)
    f = f.resize((s, s), Image.LANCZOS)
    if s <= 48:      # 小尺寸缩完会发糊，补一点锐化
        f = f.filter(ImageFilter.UnsharpMask(radius=1.0, percent=80, threshold=2))
    return f


def build_ico(path, base, sizes, gray=False):
    frames = [render(base, s, gray) for s in sizes]
    frames[-1].save(path, format="ICO", sizes=[(s, s) for s in sizes],
                    append_images=frames[:-1])


def main():
    here = os.path.dirname(os.path.abspath(__file__))
    root = os.path.dirname(here) if os.path.basename(here) == "tools" else here
    src = sys.argv[1] if len(sys.argv) > 1 else os.path.join(root, "assets", "snorlax-source.png")
    if not os.path.exists(src):
        print("找不到源图：%s" % src)
        return 1

    base = strip_white(src)
    print("  源图 %s，去底裁切后 %dx%d" % (os.path.basename(src), base.width, base.height))

    build_ico(os.path.join(root, "snorlax_on.ico"), base, SIZES)
    build_ico(os.path.join(root, "snorlax_off.ico"), base, SIZES, gray=True)
    build_ico(os.path.join(root, "app.ico"), base, SIZES)

    docs = os.path.join(root, "docs")
    os.makedirs(docs, exist_ok=True)
    render(base, 256).save(os.path.join(docs, "icon-preview.png"))

    # 小尺寸拼板（浅灰底，放大 8 倍）
    smalls, pad, scale = [16, 24, 32, 48], 10, 8
    w = sum(s * scale + pad for s in smalls) + pad
    plate = Image.new("RGBA", (w, 48 * scale + pad * 2), (243, 243, 245, 255))
    x = pad
    for s in smalls:
        f = render(base, s).resize((s * scale, s * scale), Image.NEAREST)
        plate.alpha_composite(f, (x, pad))
        x += s * scale + pad
    plate.save(os.path.join(docs, "icon-preview-small.png"))

    for p in ("snorlax_on.ico", "snorlax_off.ico", "app.ico"):
        print("  %-18s %5.1f KB" % (p, os.path.getsize(os.path.join(root, p)) / 1024))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

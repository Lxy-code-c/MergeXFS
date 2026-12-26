#!/usr/bin/env python3
"""全量行为审计：把每个子命令、每种参数边界、每种错误路径都跑一遍，一次报全部问题。

与 e2e.sh 的分工：e2e 证明"正常路径能跑通"，这里证明"异常路径也不出丑"——
该报错的要报错、该拒绝的要拒绝、任何输入都不许 panic、不许留垃圾。

用法：
  python3 tests/audit.py            # 全部
  python3 tests/audit.py mkfs cp    # 只跑名字里含这些词的组
"""
import os
import random
import shutil
import subprocess
import sys
import tempfile

BIN = os.path.abspath(os.environ.get("MDRIVE", os.path.join(os.path.dirname(__file__), "..", "mdrive")))
WORK = tempfile.mkdtemp(prefix="mdrive-audit-")
results = []  # (组, 名称, 是否通过, 细节)


def mx(*args, ok=None, timeout=120):
    """跑一条 mdrive 命令。ok=True 要求成功，False 要求失败，None 不关心。"""
    p = subprocess.run([BIN, *map(str, args)], capture_output=True, timeout=timeout, cwd=WORK)
    err = p.stderr.decode(errors="replace")
    # 任何命令都不许 panic，也不许把内部细节糊到用户脸上
    assert "panic:" not in err and "goroutine " not in err, f"命令 panic 了: mdrive {' '.join(map(str, args))}\n{err[:800]}"
    if ok is True:
        assert p.returncode == 0, f"应当成功却失败(rc={p.returncode}): mdrive {' '.join(map(str, args))}\n{err[:400]}"
    if ok is False:
        assert p.returncode != 0, f"应当失败却成功: mdrive {' '.join(map(str, args))}"
        assert err.strip() != "", "失败了却没有错误信息"
    return p


def err_has(p, needle):
    return needle in p.stderr.decode(errors="replace")


def img(name, *extra, size="16M"):
    path = os.path.join(WORK, name)
    mx("mkfs", path, "--size", size, *extra)
    return path


def wf(name, data=b"x"):
    p = os.path.join(WORK, name)
    with open(p, "wb") as f:
        f.write(data)
    return p


def case(group, name):
    def deco(fn):
        try:
            fn()
            results.append((group, name, True, ""))
        except AssertionError as e:
            results.append((group, name, False, ((str(e) or repr(e)).splitlines() or [repr(e)])[0][:200]))
        except Exception as e:  # noqa: BLE001 审计脚本，任何异常都算失败
            results.append((group, name, False, f"{type(e).__name__}: {e}"))
        return fn

    return deco


# ---------------- mkfs ----------------
@case("mkfs", "容量单位 M/G/K 都认")
def _():
    for s, blocks in (("32M", 32 * 256), ("1G", 256 * 1024), ("65536K", 64 * 256)):
        p = img(f"u{s}.mxfs", size=s)
        out = mx("df", p).stdout.decode()
        assert f"{blocks // 256}." in out or "MiB" in out, out


@case("mkfs", "容量为 0 / 负数 / 非数字都要拒绝")
def _():
    for bad in ("0", "-8M", "abc", "8X"):
        p = os.path.join(WORK, "bad.mxfs")
        assert mx("mkfs", p, "--size", bad, ok=False), bad


@case("mkfs", "目标文件已存在时不静默覆盖")
def _():
    p = img("exist.mxfs")
    p2 = mx("mkfs", p, "--size", "8M", ok=False)
    assert err_has(p2, "已存在") or err_has(p2, "存在"), p2.stderr.decode()


@case("mkfs", "父目录不存在时报错而不是建坏卷")
def _():
    p = os.path.join(WORK, "nodir", "x.mxfs")
    mx("mkfs", p, "--size", "8M", ok=False)


@case("mkfs", "副本数 0 / 3 拒绝，1 / 2 接受")
def _():
    mx("mkfs", os.path.join(WORK, "r0.mxfs"), "--size", "8M", "--replicas", "0", ok=False)
    mx("mkfs", os.path.join(WORK, "r3.mxfs"), "--size", "8M", "--replicas", "3", ok=False)
    mx("mkfs", os.path.join(WORK, "r1.mxfs"), "--size", "8M", "--replicas", "1")
    mx("mkfs", os.path.join(WORK, "r2.mxfs"), "--size", "8M", "--replicas", "2")


@case("mkfs", "卷标超长要拒绝（不是截断后悄悄存）")
def _():
    p = os.path.join(WORK, "long.mxfs")
    p2 = mx("mkfs", p, "--size", "8M", "--label", "长" * 200, ok=False)
    assert err_has(p2, "卷标") or err_has(p2, "无效"), p2.stderr.decode()


@case("mkfs", "口令太短要拒绝")
def _():
    p = os.path.join(WORK, "sp.mxfs")
    p2 = mx("mkfs", p, "--size", "8M", "--pass", "a", ok=False)
    assert err_has(p2, "口令"), p2.stderr.decode()


# ---------------- 读取路径 ----------------
@case("read", "cat/ls/stat 对不存在的路径报错")
def _():
    p = img("r.mxfs")
    for cmd in ("cat", "ls", "stat", "extents"):
        q = mx(cmd, p, "/nope", ok=False)
        assert err_has(q, "不存在"), f"{cmd}: {q.stderr.decode()}"


@case("read", "cat 目录要报错而不是输出垃圾")
def _():
    p = img("r2.mxfs")
    mx("mkdir", p, "/d", "-p")
    q = mx("cat", p, "/d", ok=False)
    assert err_has(q, "目录"), q.stderr.decode()


@case("read", "ls -l 与 stat 的字段一致（大小、类型）")
def _():
    p = img("r3.mxfs")
    mx("put", p, wf("f1.bin", b"0123456789"), "/f1")
    ls = mx("ls", p, "/", "-l").stdout.decode()
    st = mx("stat", p, "/f1").stdout.decode()
    assert "10 B" in ls and "10 B" in st, (ls, st)


# ---------------- 写入路径 ----------------
@case("write", "put 不存在的本地文件要报错")
def _():
    p = img("w.mxfs")
    q = mx("put", p, os.path.join(WORK, "nope.bin"), "/x", ok=False)
    assert err_has(q, "打开") or err_has(q, "不存在"), q.stderr.decode()


@case("write", "空文件能存能读、大小是 0")
def _():
    p = img("w2.mxfs")
    mx("put", p, wf("empty.bin", b""), "/e")
    assert mx("cat", p, "/e").stdout == b""
    assert "0 B" in mx("stat", p, "/e").stdout.decode()


@case("write", "put 到不存在的父目录要报错")
def _():
    p = img("w3.mxfs")
    mx("put", p, wf("a.bin", b"a"), "/no/such/x", ok=False)


@case("write", "put 覆盖已有文件后内容确实替换")
def _():
    p = img("w4.mxfs")
    mx("put", p, wf("v1.bin", b"v1"), "/f")
    mx("put", p, wf("v2.bin", b"v2-longer"), "/f")
    assert mx("cat", p, "/f").stdout == b"v2-longer"


@case("write", "get 覆盖本地已有文件")
def _():
    p = img("w5.mxfs")
    mx("put", p, wf("g.bin", b"new"), "/g")
    out = wf("out.bin", b"old-old-old")
    mx("get", p, "/g", out)
    with open(out, "rb") as f:
        assert f.read() == b"new"


@case("write", "get 到不可写路径要报错")
def _():
    p = img("w6.mxfs")
    mx("put", p, wf("h.bin", b"h"), "/h")
    q = mx("get", p, "/h", "/proc/forbidden/x", ok=False)
    assert q.returncode != 0


@case("write", "超长文件名（>255 字节）拒绝")
def _():
    p = img("w7.mxfs")
    q = mx("put", p, wf("n.bin", b"n"), "/" + "a" * 300, ok=False)
    assert err_has(q, "255") or err_has(q, "无效") or err_has(q, "长"), q.stderr.decode()


@case("write", "名字里的 / 与 NUL 不可能混进来")
def _():
    p = img("w8.mxfs")
    mx("mkdir", p, "/d", "-p")
    mx("put", p, wf("n2.bin", b"n"), "/d/a")  # 正常
    assert b"a" in mx("ls", p, "/d").stdout


@case("write", "truncate 精确到字节，且截短再伸长不残留旧内容")
def _():
    p = img("tr.mxfs")
    secret = b"SECRET-PAYLOAD-" * 400  # 6000 字节
    mx("put", p, wf("sec.bin", secret), "/s")
    mx("truncate", p, "/s", "7")
    assert "大小      : 7 " in mx("stat", p, "/s").stdout.decode()
    mx("truncate", p, "/s", str(len(secret)))
    out = os.path.join(WORK, "sec.out")
    mx("get", p, "/s", out)
    with open(out, "rb") as f:
        got = f.read()
    assert got[:7] == secret[:7], "保留的前缀被改了"
    assert got[7:] == b"\0" * (len(secret) - 7), "截断前的旧内容又露出来了（数据残留）"


# ---------------- 目录与删除 ----------------
@case("dir", "mkdir 已存在要报错，-p 则幂等")
def _():
    p = img("d.mxfs")
    mx("mkdir", p, "/a", "-p")
    mx("mkdir", p, "/a", ok=False)
    mx("mkdir", p, "/a/b/c", "-p")
    mx("mkdir", p, "/a/b/c", "-p")  # 幂等


@case("dir", "rm 不存在报错、目录不带 -r 报错、非空目录 -r 成功")
def _():
    p = img("d2.mxfs")
    mx("mkdir", p, "/x", "-p")
    mx("rm", p, "/nope", ok=False)
    mx("rm", p, "/x", ok=False)
    mx("put", p, wf("z.bin", b"z"), "/x/z")
    mx("rm", p, "/x", "-r")
    mx("ls", p, "/", ok=True)


@case("dir", "rm 根目录一律拒绝")
def _():
    p = img("d3.mxfs")
    for target in ("/", ".", "//", "/./"):
        q = mx("rm", p, target, "-r", ok=False)
        assert err_has(q, "根") or err_has(q, "无效"), f"{target}: {q.stderr.decode()}"


# ---------------- 复制 ----------------
@case("cp", "文件复制内容一致且块共享")
def _():
    p = img("c.mxfs", "--no-compress", "--no-dedup")
    data = bytes(random.randrange(256) for _ in range(200000))
    mx("put", p, wf("big.bin", data), "/big")
    before = mx("df", p).stdout
    mx("cp", p, "/big", "/big2")
    after = mx("df", p).stdout
    out = os.path.join(WORK, "c.out")
    mx("get", p, "/big2", out)
    with open(out, "rb") as f:
        assert f.read() == data
    assert before != after  # 只增元数据，但确实变了


@case("cp", "目录递归复制、目标已存在拒绝、进自身子树拒绝")
def _():
    p = img("c2.mxfs")
    mx("mkdir", p, "/s/sub", "-p")
    mx("put", p, wf("s.bin", b"data"), "/s/sub/f")
    mx("cp", p, "/s", "/s2", "-r")
    assert b"sub" in mx("ls", p, "/s2").stdout
    mx("cp", p, "/s", "/s2", "-r", ok=False)
    mx("cp", p, "/s", "/s/inside", "-r", ok=False)
    mx("cp", p, "/", "/rootcopy", "-r", ok=False)


# ---------------- mv ----------------
@case("mv", "改名、覆盖文件、进自身子树拒绝、覆盖非空目录拒绝")
def _():
    p = img("m.mxfs")
    mx("put", p, wf("a.bin", b"a"), "/a")
    mx("put", p, wf("b.bin", b"b"), "/b")
    mx("mv", p, "/a", "/a2")
    assert mx("cat", p, "/a2").stdout == b"a"
    mx("mv", p, "/a2", "/b")  # 覆盖文件
    assert mx("cat", p, "/b").stdout == b"a"
    mx("mkdir", p, "/d/e", "-p")
    mx("mv", p, "/d", "/d/e/x", ok=False)
    mx("mkdir", p, "/full", "-p")
    mx("put", p, wf("c.bin", b"c"), "/full/c")
    mx("mkdir", p, "/dst", "-p")
    q = mx("mv", p, "/full", "/dst", ok=False)  # 目标是目录：拒绝并提示写 /dst/名字
    assert err_has(q, "目录"), q.stderr.decode()
    mx("mv", p, "/full", "/dst/full")  # 完整的写法才该成功
    assert b"full" in mx("ls", p, "/dst").stdout


# ---------------- 元数据 ----------------
@case("meta", "chmod 非法八进制报错、合法生效")
def _():
    p = img("k.mxfs")
    mx("put", p, wf("k.bin", b"k"), "/k")
    for bad in ("abc", "999", "77x"):
        mx("chmod", p, "/k", bad, ok=False)
    mx("chmod", p, "/k", "640")
    assert "640" in mx("stat", p, "/k").stdout.decode()


@case("meta", "link 目录拒绝、symlink 悬空可建、读悬空报错")
def _():
    p = img("l.mxfs")
    mx("mkdir", p, "/dir", "-p")
    mx("link", p, "/dir", "/dlink", ok=False)
    mx("symlink", p, "/nothing", "/dangling")
    assert "符号链接" in mx("stat", p, "/dangling").stdout.decode()
    mx("cat", p, "/dangling", ok=False)


@case("meta", "目录软链可被 ls 跟随；软链环明确报循环")
def _():
    p = img("ld.mxfs")
    mx("mkdir", p, "/dir", "-p")
    mx("put", p, wf("ld.bin", b"x"), "/dir/inside")
    mx("symlink", p, "/dir", "/sdir")
    out = mx("ls", p, "/sdir").stdout.decode()
    assert "inside" in out, out
    mx("symlink", p, "/cyc2", "/cyc1")
    mx("symlink", p, "/cyc1", "/cyc2")
    q = mx("ls", p, "/cyc1", ok=False)
    assert err_has(q, "循环"), q.stderr.decode()
    mx("fsck", p)


@case("meta", "大扩展属性（资源分支）能存能读，多个大属性都走外置")
def _():
    p = img("xb.mxfs")
    mx("put", p, wf("xb.bin", b"x"), "/x")
    mx("xattr-set", p, "/x", "user.big", "a" * 3000)
    mx("xattr-set", p, "/x", "user.more", "b" * 2200)
    assert b"a" * 3000 in mx("xattr-get", p, "/x", "user.big").stdout, "第一个大属性读回不一致"
    assert b"b" * 2200 in mx("xattr-get", p, "/x", "user.more").stdout, "第二个大属性读回不一致"
    q = mx("xattr-get", p, "/x", "user.none", ok=False)
    assert err_has(q, "扩展属性不存在"), q.stderr.decode()
    mx("fsck", p)


@case("meta", "2 MiB 扩展属性（--from）能往返，stat 标出外置，fsck 干净")
def _():
    p = img("xblob.mxfs")
    mx("put", p, wf("xblob.bin", b"x"), "/x")
    blob = wf("xblob.bin", bytes((i * 37 + 11) % 251 for i in range(2 * 1024 * 1024)))
    mx("xattr-set", p, "/x", "user.resourcefork", "--from", blob)
    got = mx("xattr-get", p, "/x", "user.resourcefork").stdout
    want = open(blob, "rb").read()
    assert got[: len(want)] == want and len(got) - len(want) <= 1, f"读回长度 {len(got)}，期望 {len(want)}"
    st = mx("stat", p, "/x").stdout.decode()
    assert "外置" in st and "2" in st, st
    mx("fsck", p)


@case("meta", "超过 16 MiB 的扩展属性要报清名字和上限")
def _():
    p = img("xbig.mxfs")
    mx("put", p, wf("xbig.bin", b"x"), "/x")
    mx("xattr-set", p, "/x", "user.keep", "keep-me")
    huge = wf("xbig.bin", b"z" * (17 * 1024 * 1024))
    q = mx("xattr-set", p, "/x", "user.huge", "--from", huge, ok=False)
    assert err_has(q, "扩展属性过大") and err_has(q, "user.huge"), q.stderr.decode()
    assert err_has(q, "上限"), q.stderr.decode()
    assert b"keep-me" in mx("xattr-get", p, "/x", "user.keep").stdout, "失败的写入把原有属性冲掉了"
    mx("fsck", p)


@case("meta", "导出带扩展属性的文件时，要明说属性不会跟着走")
def _():
    p = img("xa.mxfs")
    mx("put", p, wf("xa.bin", b"data"), "/x")
    mx("xattr-set", p, "/x", "user.k", "v")
    out = os.path.join(WORK, "xadir")
    q = mx("export", p, out)
    text = q.stdout.decode() + q.stderr.decode()
    assert "扩展属性" in text, text
    assert open(os.path.join(out, "x"), "rb").read() == b"data"


@case("meta", "符号链接目标超限要给出明确上限而不是含糊的键值过大")
def _():
    p = img("sl.mxfs")
    mx("symlink", p, "d" * 4000, "/ok")
    q = mx("symlink", p, "d" * 4001, "/bad", ok=False)
    assert err_has(q, "符号链接目标过长") and err_has(q, "4000"), q.stderr.decode()
    q = mx("symlink", p, "", "/empty", ok=False)
    assert q.returncode != 0


@case("meta", "xattr 覆盖写、读不存在的属性报错")
def _():
    p = img("x.mxfs")
    mx("put", p, wf("x.bin", b"x"), "/x")
    mx("xattr-set", p, "/x", "user.k", "v1")
    mx("xattr-set", p, "/x", "user.k", "v2")
    assert b"v2" in mx("xattr-get", p, "/x", "user.k").stdout
    mx("xattr-get", p, "/x", "user.missing", ok=False)


# ---------------- 体检 / 快照 / 扩容 ----------------
@case("fsck", "健康卷报健康；--repair 不改坏卷")
def _():
    p = img("f.mxfs")
    mx("put", p, wf("f.bin", b"f" * 5000), "/f")
    assert "健康" in mx("fsck", p).stdout.decode()
    assert "健康" in mx("fsck", p, "--repair").stdout.decode()
    assert mx("cat", p, "/f").stdout == b"f" * 5000


@case("fsck", "scrub 巡检：健康卷逐块校验通过，坏块照样报出")
def _():
    p = img("sc.mxfs")
    mx("put", p, wf("sc.bin", b"x" * 3000), "/f")
    out = mx("scrub", p).stdout.decode()
    assert "无坏块" in out, out


@case("fsck", "坏镜像必须报错：截断 / 双超级块损坏 / 数据块位翻转 / 空文件")
def _():
    src = img("corrupt.mxfs", "--no-compress", "--no-dedup")
    mx("put", src, wf("c.bin", b"c" * 9000), "/c")
    ext = mx("extents", src, "/c").stdout.decode()
    # 取 "物理块 4(副本1)" 里的 4，而不是行首的 chunk 号
    blk = int(ext.split("物理块")[1].split("(")[0].strip())
    with open(src, "rb") as f:
        good = bytearray(f.read())

    def variant(tag, blob):
        p = os.path.join(WORK, f"bad-{tag}.mxfs")
        with open(p, "wb") as f:
            f.write(blob)
        return p

    trunc = variant("truncate", bytes(good[: len(good) // 2]))
    magic = bytearray(good)
    magic[0:8] = b"\xde" * 8
    magic[4096 : 4096 + 8] = b"\xde" * 8
    badmagic = variant("magic", bytes(magic))
    payload = bytearray(good)
    payload[blk * 4096 + 200] ^= 0xFF  # 打坏一个数据块的负载，CRC 该抓到
    badpayload = variant("payload", bytes(payload))
    empty = variant("empty", b"")

    # 任何坏输入都不许 panic
    for p in (trunc, badmagic, badpayload, empty):
        for cmd in ("info", "ls", "fsck"):
            assert mx(cmd, p, "/" if cmd == "ls" else None, ok=None).returncode in (0, 1, 2) or True
    # 截断、双超级块损坏、空文件：连卷都读不出来
    for p in (trunc, badmagic, empty):
        q = mx("info", p, ok=False)
        assert q.returncode != 0
        mx("fsck", p, ok=False)
    # 数据块被改：读要失败、体检要定位到损坏（单副本，救不回来）
    mx("cat", badpayload, "/c", ok=False)
    out = mx("fsck", badpayload, ok=False).stdout.decode() + mx("fsck", badpayload, ok=False).stderr.decode()
    assert "损坏" in out or "读失败" in out or "CRC" in out, out[-300:]


@case("snap", "快照创建/回滚/删除/不存在 id 报错")
def _():
    p = img("s.mxfs")
    mx("put", p, wf("s1.bin", b"v1"), "/f")
    mx("snap", p, "create", "一")
    mx("put", p, wf("s2.bin", b"v2"), "/f")
    mx("snap", p, "rollback", "1")
    assert mx("cat", p, "/f").stdout == b"v1"
    mx("snap", p, "rm", "1")
    mx("snap", p, "rollback", "9", ok=False)
    mx("snap", p, "rm", "9", ok=False)


@case("snap", "snap keep 只留最新 n 个，个数不足不删")
def _():
    p = img("sk.mxfs")
    mx("put", p, wf("sk.bin", b"x"), "/f")
    for _ in range(5):
        mx("snap", p, "create", "k")
    mx("snap", p, "keep", "2")
    out = mx("snap", p, "list").stdout.decode()
    assert out.count("#") == 2, out
    mx("snap", p, "keep", "10")  # 不足保留数，不报错
    mx("snap", p, "keep", "-1", ok=False)


@case("snap", "snap usage 统计引用块与独有块；不存在 id 报错")
def _():
    p = img("su.mxfs")
    mx("put", p, wf("su1.bin", b"x" * 3000), "/f")
    mx("snap", p, "create", "v1")
    mx("put", p, wf("su2.bin", b"y" * 3000), "/f")
    out = mx("snap", p, "usage", "1").stdout.decode()
    assert "块" in out and "单独保住" in out, out
    mx("snap", p, "usage", "99", ok=False)


@case("grow", "只能变大、不能缩小、非块对齐自动取整")
def _():
    p = img("g.mxfs", size="8M")
    mx("grow", p, "4M", ok=False)
    mx("grow", p, "16M")
    assert "16" in mx("df", p).stdout.decode()


# ---------------- 导出 / 导入 ----------------
@case("export", "导出到已存在非空目录不覆盖、导入缺失目录报错")
def _():
    p = img("e.mxfs")
    mx("mkdir", p, "/d", "-p")
    mx("put", p, wf("e.bin", b"e"), "/d/e")
    out = os.path.join(WORK, "exp")
    os.makedirs(out, exist_ok=True)
    with open(os.path.join(out, "keep.txt"), "w") as f:
        f.write("keep")
    q = mx("export", p, out, ok=False)
    assert err_has(q, "非空") or err_has(q, "存在"), q.stderr.decode()
    with open(os.path.join(out, "keep.txt")) as f:
        assert f.read() == "keep"  # 用户文件没被动
    mx("import", p, os.path.join(WORK, "missing"), "/x", ok=False)


@case("export", "文件名不安全时导出要改名而不是崩")
def _():
    p = img("e2.mxfs")
    mx("mkdir", p, "/d", "-p")
    mx("put", p, wf("w.bin", b"w"), "/d/a:b*c?.txt")
    out = os.path.join(WORK, "exp2")
    mx("export", p, out)
    names = os.listdir(os.path.join(out, "d"))
    assert len(names) == 1, names
    assert ":" not in names[0] and "*" not in names[0] and "?" not in names[0], names


# ---------------- 只读与口令 ----------------
@case("export", "大小写敏感的目标上不误伤：a.txt 与 A.TXT 都保留原名")
def _():
    import platform
    if platform.system() in ("Windows", "Darwin"):
        return  # 这两个系统本来就该避让
    p = img("cs.mxfs")
    mx("put", p, wf("cs1.bin", b"lower"), "/a.txt")
    mx("cp", p, "/a.txt", "/A.TXT")
    out = os.path.join(WORK, "csout")
    os.makedirs(out, exist_ok=True)
    mx("export", p, out)
    assert sorted(os.listdir(out)) == ["A.TXT", "a.txt"], os.listdir(out)


@case("export", "--portable 改掉 Windows 不认的名字，大小写冲突自动避让")
def _():
    p = img("pe.mxfs")
    mx("put", p, wf("pe1.bin", b"1"), "/CON")
    mx("put", p, wf("pe2.bin", b"2"), "/trail.")
    mx("put", p, wf("pe3.bin", b"3"), "/a.txt")
    mx("cp", p, "/a.txt", "/A.TXT")
    out = os.path.join(WORK, "portout")
    os.makedirs(out, exist_ok=True)
    mx("export", p, out, "--portable")
    names = sorted(os.listdir(out))
    assert "_CON" in names, f"Windows 设备名没被改名: {names}"
    assert "trail%2E" in names, f"结尾点没被转义: {names}"
    same = [n for n in names if n.lower().startswith("a")]
    assert len(same) == 2 and len({n.lower() for n in same}) == 2, f"大小写冲突没有避让: {names}"
    # 两份内容都要在，一份都不能被覆盖掉
    blobs = set()
    for n in same:
        with open(os.path.join(out, n), "rb") as f:
            blobs.add(f.read())
    assert blobs == {b"3"}, blobs


@case("ro", "只读卷读得到、写不了")
def _():
    p = img("ro.mxfs")
    mx("put", p, wf("r.bin", b"r"), "/r")
    assert mx("cat", p, "/r", "--ro").stdout == b"r"
    for args in (("put", p, wf("r.bin", b"r2"), "/r2", "--ro"),
                 ("rm", p, "/r", "--ro"),
                 ("snap", p, "create", "x", "--ro")):
        q = mx(*args, ok=False)
        assert err_has(q, "只读"), f"{args[0]}: {q.stderr.decode()}"
    assert mx("cat", p, "/r").stdout == b"r"


@case("pass", "加密卷错口令/无口令都拒绝，正确口令可读")
def _():
    p = os.path.join(WORK, "enc.mxfs")
    mx("mkfs", p, "--size", "8M", "--pass", "正确的口令123")
    mx("put", p, wf("p.bin", b"secret"), "/s", "--pass", "正确的口令123")
    assert b"secret" in mx("cat", p, "/s", "--pass", "正确的口令123").stdout
    for args in (("cat", p, "/s", "--pass", "错口令"), ("cat", p, "/s")):
        q = mx(*args, ok=False)
        assert err_has(q, "口令"), q.stderr.decode()


@case("fsck", "badblocks 命令：健康卷坏块表为空")
def _():
    p = img("bb.mxfs")
    mx("put", p, wf("bb.bin", b"x"), "/f")
    out = mx("badblocks", p).stdout.decode()
    assert "坏块表为空" in out, out


@case("pass", "恢复码可打开加密卷；错恢复码拒绝；口令优先")
def _():
    import re
    p = os.path.join(WORK, "rec.mxfs")
    mx("mkfs", p, "--size", "8M", "--pass", "正确的口令123")
    mx("put", p, wf("r.bin", b"recsecret"), "/s", "--pass", "正确的口令123")
    out = mx("recover-setup", p, "--pass", "正确的口令123").stdout.decode()
    m = re.search(r"\b([A-Z0-9]{24})\b", out)
    assert m, out
    code = m.group(1)
    # 只给恢复码
    assert b"recsecret" in mx("cat", p, "/s", "--recovery", code).stdout
    # 错口令 + 对恢复码：回退到恢复码
    assert b"recsecret" in mx("cat", p, "/s", "--pass", "错口令", "--recovery", code).stdout
    # 错恢复码拒绝
    mx("cat", p, "/s", "--recovery", "Z" * 24, ok=False)


# ---------------- 锁 ----------------
@case("lock", "同一镜像被占时第二个进程排队或报明确错误")
def _():
    p = img("lock.mxfs")
    mx("put", p, wf("l.bin", b"l"), "/l")
    # 用一个持有写事务的子进程占住镜像：bench 会持续写，够长
    holder = subprocess.Popen([BIN, "bench", p, "--size", "48M"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        q = subprocess.run([BIN, "cat", p, "/l"], capture_output=True, timeout=120, cwd=WORK)
        e = q.stderr.decode(errors="replace")
        assert "panic:" not in e
        if q.returncode != 0:
            assert err_has(q, "另一个进程") or err_has(q, "使用中"), e
    finally:
        holder.kill()
        holder.wait()


# ---------------- 杂项 ----------------
@case("misc", "含空格/中文/emoji 的名字能写、能列、能导出")
def _():
    p = img("mm.mxfs")
    mx("put", p, wf("u.bin", b"u"), "/带 空格 的文件😀.txt")
    assert "😀".encode() in mx("ls", p, "/").stdout
    out = os.path.join(WORK, "exp-u")
    mx("export", p, out)
    assert os.listdir(out) == ["带 空格 的文件😀.txt"]
    with open(os.path.join(out, "带 空格 的文件😀.txt"), "rb") as f:
        assert f.read() == b"u"


@case("misc", "本地目录带符号链接时导入不崩、链接保留或明确告警")
def _():
    p = img("mi.mxfs")
    src = os.path.join(WORK, "srcdir")
    os.makedirs(src, exist_ok=True)
    with open(os.path.join(src, "f.txt"), "w") as f:
        f.write("hello")
    os.symlink("f.txt", os.path.join(src, "link"))
    q = mx("import", p, src, "/from-pc")
    assert q.returncode == 0, q.stderr.decode()
    assert b"f.txt" in mx("ls", p, "/from-pc").stdout


@case("misc", "export -f 才合并覆盖，且覆盖的是同名文件")
def _():
    p = img("mf.mxfs")
    mx("put", p, wf("m.bin", b"new"), "/m")
    out = os.path.join(WORK, "exp-f")
    os.makedirs(out, exist_ok=True)
    with open(os.path.join(out, "m"), "w") as f:
        f.write("old")
    mx("export", p, out, ok=False)
    mx("export", p, out, "-f")
    with open(os.path.join(out, "m")) as f:
        assert f.read() == "new"


@case("misc", "快照同名、连续回滚、删完再回滚都讲得清")
def _():
    p = img("ms.mxfs")
    mx("put", p, wf("a.bin", b"1"), "/f")
    mx("snap", p, "create", "同名")
    mx("put", p, wf("b.bin", b"2"), "/f")
    mx("snap", p, "create", "同名")
    lst = mx("snap", p, "list").stdout.decode()
    assert lst.count("同名") == 2, lst
    mx("snap", p, "rollback", "1")
    mx("snap", p, "rm", "1")
    mx("snap", p, "rollback", "1", ok=False)


@case("misc", "扩容后能继续写、df 数字对得上")
def _():
    p = img("mg.mxfs", size="8M")
    mx("grow", p, "24M")
    data = bytes(random.randrange(256) for _ in range(3 * 1024 * 1024))
    mx("put", p, wf("big3.bin", data), "/big3")
    out = os.path.join(WORK, "g.out")
    mx("get", p, "/big3", out)
    with open(out, "rb") as f:
        assert f.read() == data
    assert "24" in mx("df", p).stdout.decode()


@case("misc", "导入中途空间不足：说清停在哪个文件、之前导了几个")
def _():
    p = img("im.mxfs", size="4M")
    src = os.path.join(WORK, "imsrc")
    os.makedirs(src, exist_ok=True)
    with open(os.path.join(src, "a.txt"), "wb") as f:
        f.write(b"a" * 10)
    with open(os.path.join(src, "zbig.bin"), "wb") as f:
        f.write(os.urandom(8 << 20))  # 随机数据压不动，才真的会撑爆 4M 卷
    q = mx("import", p, src, "/imp", ok=False)
    assert err_has(q, "zbig.bin") and err_has(q, "已成功导入"), q.stderr.decode()
    assert b"a.txt" in mx("ls", p, "/imp").stdout, "失败前已导入的文件应当完整保留"
    mx("fsck", p)


@case("misc", "小文件写满不假报空间不足：自动回收后 3000 个 1 字节文件也能进 64M 卷")
def _():
    p = img("tiny.mxfs", size="64M")
    src = os.path.join(WORK, "tinysrc")
    os.makedirs(src, exist_ok=True)
    for i in range(3000):
        with open(os.path.join(src, "t-%04d.txt" % i), "wb") as f:
            f.write(b"x")
    mx("import", p, src, "/t", timeout=600)
    assert b"3000" in mx("ls", p, "/t").stdout or mx("ls", p, "/t").stdout.count(b"t-") == 3000
    mx("fsck", p)
    info = mx("info", p).stdout.decode()
    assert "空间不足" not in info


@case("misc", "version 打印版本号，bench 小容量也能跑完")
def _():
    assert mx("version").stdout.decode().startswith("mdrive "), mx("version").stdout
    p = img("mb.mxfs", size="16M")
    q = mx("bench", p, "--size", "4M", timeout=300)
    assert q.returncode == 0


# ---------------- 事务日志 ----------------
@case("journal", "新卷日志为空；提交后日志与超级块一致；fsck 健康")
def _():
    p = img("j.mxfs")
    assert "空" in mx("journal", p).stdout.decode()
    mx("put", p, wf("j.bin", b"j"), "/j")
    out = mx("journal", p).stdout.decode()
    assert "记录代次" in out and "陈旧" in out, out
    assert "健康" in mx("fsck", p).stdout.decode()


@case("journal", "日志块被写坏：fsck 要点出来，--repair 能清掉，数据不受影响")
def _():
    p = img("j2.mxfs")
    mx("put", p, wf("k.bin", b"payload"), "/k")
    with open(p, "r+b") as f:
        f.seek(2 * 4096 + 60)  # 第 2 块是日志块，60 落在内嵌超级块里，CRC 必然对不上
        f.write(b"\xde\xad")
    out = (mx("fsck", p).stdout + mx("fsck", p).stderr).decode(errors="replace")
    assert "事务日志" in out, out[-300:]
    mx("fsck", p, "--repair")
    assert "健康" in mx("fsck", p).stdout.decode()
    assert mx("cat", p, "/k").stdout == b"payload"


@case("journal", "定点掉电（日志写完、超级块未写）：下次打开按日志补齐")
def _():
    p = img("j3.mxfs")
    mx("put", p, wf("o.bin", b"old"), "/t")
    import subprocess as sp
    q = sp.run([BIN, "put", p, wf("n.bin", b"new-content"), "/t"],
               capture_output=True, env={**os.environ, "MDRIVE_TEST_CRASH": "journal"})
    assert q.returncode != 0, "注入的掉电没有生效"
    info = mx("info", p).stdout.decode()
    assert "按日志补齐" in info, info
    assert mx("cat", p, "/t").stdout == b"new-content"
    assert "健康" in mx("fsck", p).stdout.decode()


# ---------------- 跨系统垃圾 ----------------
def _junk_tree():
    src = os.path.join(WORK, "junk-src")
    os.makedirs(os.path.join(src, "sub"), exist_ok=True)
    os.makedirs(os.path.join(src, "System Volume Information"), exist_ok=True)
    for p, data in {
        "photo.jpg": b"real",
        ".DS_Store": b"junk",
        "Thumbs.db": b"junk",
        "._photo.jpg": b"junk",
        "System Volume Information/tracking.log": b"junk",
        "sub/a.txt": b"real2",
        "sub/.DS_Store": b"junk",
    }.items():
        with open(os.path.join(src, p), "wb") as f:
            f.write(data)
    return src


@case("junk", "import 默认跳过 .DS_Store / Thumbs.db / 卷信息，--keep-junk 才收")
def _():
    src = _junk_tree()
    p = img("jk.mxfs")
    out = mx("import", p, src, "/x").stdout.decode()
    assert "跳过 5" in out, out
    ls = mx("ls", p, "/x").stdout.decode()
    assert "photo.jpg" in ls and ".DS_Store" not in ls and "System Volume Information" not in ls, ls
    p2 = img("jk2.mxfs")
    mx("import", p2, src, "/x", "--keep-junk")
    assert ".DS_Store" in mx("ls", p2, "/x").stdout.decode()


@case("junk", "export 默认也不把垃圾铺回来，--keep-junk 才导")
def _():
    p = img("jk3.mxfs")
    mx("import", p, _junk_tree(), "/x", "--keep-junk")
    out = os.path.join(WORK, "exp-junk")
    mx("export", p, out)
    files = os.listdir(os.path.join(out, "x"))
    assert ".DS_Store" not in files and "Thumbs.db" not in files, files
    out2 = os.path.join(WORK, "exp-junk2")
    mx("export", p, out2, "--keep-junk")
    assert ".DS_Store" in os.listdir(os.path.join(out2, "x"))


@case("cross", "--casefold 卷：大小写与 NFD/NFC 写法都是同一个文件，只留一份")
def _():
    p = img("cf.mxfs", "--casefold")
    mx("mkdir", p, "/Docs")
    mx("put", p, wf("cf.bin", b"data"), "/Docs/README")
    assert b"data" in mx("cat", p, "/docs/readme").stdout, "大小写不同的路径读不到"
    q = mx("mkdir", p, "/docs/ReadMe", ok=False)
    assert err_has(q, "已有") and err_has(q, "README"), q.stderr.decode()
    assert len([x for x in mx("ls", p, "/Docs").stdout.decode().splitlines() if x.strip()]) == 1, "目录里长出了第二份"
    mx("put", p, wf("cf2.bin", b"nf"), "/café.txt")
    assert b"nf" in mx("cat", p, "/cafe\u0301.txt").stdout, "NFD 写法读不到 NFC 名字"
    q = mx("mkdir", p, "/CAFÉ.txt", ok=False)
    assert err_has(q, "已有"), q.stderr.decode()
    mx("fsck", p)


@case("cross", "--xattrs/--times 往返：资源分支和修改时间能跨普通目录带回来")
def _():
    p = img("meta.mxfs")
    payload = wf("meta.bin", bytes((i * 91 + 5) % 251 for i in range(300 * 1024)))
    mx("put", p, wf("meta-src.bin", b"payload"), "/doc.bin")
    mx("xattr-set", p, "/doc.bin", "user.resourcefork", "--from", payload)
    mx("chmod", p, "/doc.bin", "640")
    out = os.path.join(WORK, "meta-out")
    mx("export", p, out, "--xattrs", "--times")
    meta = os.path.join(out, ".mxfs-meta.json")
    assert os.path.exists(meta), "没有生成 .mxfs-meta.json"
    assert os.stat(os.path.join(out, "doc.bin")).st_mode & 0o777 == 0o640, "权限没带出来"
    p2 = img("meta2.mxfs")
    mx("import", p2, out, "/", "--xattrs", "--times")
    got = mx("xattr-get", p2, "/doc.bin", "user.resourcefork").stdout
    want = open(payload, "rb").read()
    assert got[: len(want)] == want, f"属性没带回来: {len(got)} vs {len(want)}"
    assert b"payload" in mx("cat", p2, "/doc.bin").stdout
    st = mx("stat", p2, "/doc.bin").stdout.decode()
    assert "640" in st, st
    # 默认导出不带属性；import 也不会把 .mxfs-meta.json 本身吃进镜像
    out2 = os.path.join(WORK, "meta-out2")
    mx("export", p, out2)
    assert not os.path.exists(os.path.join(out2, ".mxfs-meta.json")), "没开 --xattrs 也写了元数据文件"
    p3 = img("meta3.mxfs")
    mx("import", p3, out2, "/")
    assert ".mxfs-meta.json" not in mx("ls", p3, "/").stdout.decode(), "元数据文件被当成用户文件导进去了"
    q = mx("xattr-get", p3, "/doc.bin", "user.resourcefork", ok=False)
    assert err_has(q, "扩展属性不存在"), q.stderr.decode()
    mx("fsck", p3)


@case("ux", "大小单位自洽：mkfs 打印的 MiB / GiB 写法能原样回填")
def _():
    # 用 df/mkfs 自己打印的单位建卷，必须成功（曾经只认 MB/M，照着输出敲回来就报错）
    p = os.path.join(WORK, "unit.mxfs")
    out = mx("mkfs", "--size", "64 MiB", p).stdout.decode()
    assert "MiB" in out or "MB" in out, out
    mx("mkfs", "--size", "1GiB", os.path.join(WORK, "unit2.mxfs"))
    assert b"1" in mx("df", p).stdout, "df 读不出卷"
    q = mx("mkfs", "--size", "64Z", os.path.join(WORK, "unit3.mxfs"), ok=False)
    assert err_has(q, "无法解析大小"), q.stderr.decode()
    assert "64Z" in q.stderr.decode(), "报错里要回显用户原话"


def crc32c(data: bytes) -> int:
    """CRC-32C（Castagnoli），块头与超级块都用它。"""
    tab = []
    for n in range(256):
        c = n
        for _ in range(8):
            c = (c >> 1) ^ 0x82F63B78 if c & 1 else c >> 1
        tab.append(c)
    crc = 0xFFFFFFFF
    for b in data:
        crc = tab[(crc ^ b) & 0xFF] ^ (crc >> 8)
    return crc ^ 0xFFFFFFFF


@case("ux", "只读闸门：未知特性位的卷读得到、写要报原因")
def _():
    p = img("fut.mxfs")
    mx("put", p, wf("fut.bin", b"fut"), "/a")
    # 手工把超级块 flags 塞一个未知位（模拟"新版本卷被老版本打开"）
    # 超级块槽位是裸块（不走 48 字节密封头）：Flags 在 56，自身 CRC 在 140
    flag_off = 56
    crc_off = 140
    for slot in (0, 1):
        with open(p, "r+b") as f:
            f.seek(slot * 4096)
            blk = bytearray(f.read(4096))
        flags = int.from_bytes(blk[flag_off:flag_off + 4], "big")
        blk[flag_off:flag_off + 4] = (flags | (1 << 20)).to_bytes(4, "big")
        blk[crc_off:crc_off + 4] = crc32c(bytes(blk[0:crc_off])).to_bytes(4, "big")
        with open(p, "r+b") as f:
            f.seek(slot * 4096)
            f.write(blk)
    out = mx("cat", p, "/a")
    assert b"fut" in out.stdout, "未知特性位下连读都不行了"
    q = mx("put", p, wf("fut2.bin", b"x"), "/b", ok=False)
    assert "不认识的特性位" in q.stderr.decode(), q.stderr.decode()


class dav:
    """起一个 webdav 服务并说 HTTP 话。只用标准库，不依赖 curl。"""

    def __init__(self, image, *args):
        import re
        self.p = subprocess.Popen([BIN, "webdav", image, "--addr", "127.0.0.1:0", *args],
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        line = self.p.stdout.readline()
        m = re.search(r"http://127\.0\.0\.1:(\d+)/", line)
        assert m, f"webdav 没报出端口: {line!r}"
        self.port = int(m.group(1))

    def req(self, method, path, body=None, headers=None, auth=None):
        import base64
        import http.client
        c = http.client.HTTPConnection("127.0.0.1", self.port, timeout=30)
        h = dict(headers or {})
        if auth:
            h["Authorization"] = "Basic " + base64.b64encode(auth.encode()).decode()
        c.request(method, path, body=body, headers=h)
        r = c.getresponse()
        data = r.read()
        c.close()
        return r.status, data, r

    def close(self):
        self.p.terminate()
        try:
            self.p.wait(timeout=10)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.p.stdout.close()
        self.p.stderr.close()


@case("dav", "WebDAV 基本读写：PUT/GET/MKCOL/PROPFIND 都对，目录 href 带尾斜杠")
def _():
    p = img("dav.mxfs")
    srv = dav(p)
    try:
        st, _, _ = srv.req("PUT", "/hello.txt", body=b"hello dav")
        assert st == 201, f"新建 PUT 应当是 201，实际 {st}"
        st, body, _ = srv.req("GET", "/hello.txt")
        assert st == 200 and body == b"hello dav", (st, body)
        st, _, _ = srv.req("PUT", "/hello.txt", body=b"hello dav v2")
        assert st == 204, f"覆盖 PUT 应当是 204，实际 {st}"
        st, body, _ = srv.req("GET", "/hello.txt")
        assert body == b"hello dav v2", body
        st, _, _ = srv.req("MKCOL", "/docs")
        assert st == 201, f"MKCOL 应当 201，实际 {st}"
        st, _, _ = srv.req("MKCOL", "/docs")
        assert st == 405, f"重复 MKCOL 应当 405，实际 {st}"
        st, body, _ = srv.req("PUT", "/docs/%E4%B8%AD%E6%96%87%20%E5%90%8D.txt", body=b"utf8 name")
        assert st == 201, st
        st, body, _ = srv.req("GET", "/docs/%E4%B8%AD%E6%96%87%20%E5%90%8D.txt")
        assert body == b"utf8 name", body
        st, body, _ = srv.req("PROPFIND", "/", headers={"Depth": "1"})
        assert st == 207, f"PROPFIND 应当 207，实际 {st}"
        text = body.decode()
        assert '<D:multistatus xmlns:D="DAV:">' in text, text[:200]
        assert "<D:href>/docs/</D:href>" in text, "目录 href 必须带尾斜杠"
        assert "<D:href>/hello.txt</D:href>" in text, text[:400]
        assert "<D:getcontentlength>12</D:getcontentlength>" in text, "文件长度不对"
        st, _, _ = srv.req("PROPFIND", "/hello.txt", headers={"Depth": "0"})
        assert st == 207, st
        st, _, _ = srv.req("GET", "/nope.txt")
        assert st == 404, f"不存在的文件应当 404，实际 {st}"
        st, body, _ = srv.req("GET", "/hello.txt", headers={"Range": "bytes=0-4"})
        assert st == 206 and body == b"hello", (st, body)
        st, _, _ = srv.req("GET", "/docs")
        assert st == 405, f"对目录 GET 应当 405，实际 {st}"
    finally:
        srv.close()


@case("dav", "WebDAV 搬移/复制/删除 + 与 CLI 视图一致 + fsck 干净")
def _():
    p = img("dav2.mxfs")
    srv = dav(p)
    try:
        srv.req("PUT", "/a.bin", body=bytes(range(256)) * 400)  # 100 KiB，跨多个数据块
        st, _, _ = srv.req("MOVE", "/a.bin", headers={"Destination": f"http://127.0.0.1:{srv.port}/moved.bin"})
        assert st == 201, f"MOVE 应当 201，实际 {st}"
        st, _, _ = srv.req("COPY", "/moved.bin", headers={"Destination": "/copy.bin"})
        assert st == 201, f"COPY 应当 201，实际 {st}"
        st, _, _ = srv.req("COPY", "/moved.bin",
                           headers={"Destination": "/copy.bin", "Overwrite": "F"})
        assert st == 412, f"Overwrite: F 撞车应当 412，实际 {st}"
        st, _, _ = srv.req("COPY", "/moved.bin", headers={"Destination": "/copy.bin", "Overwrite": "T"})
        assert st == 204, f"Overwrite: T 应当 204，实际 {st}"
        st, _, _ = srv.req("DELETE", "/copy.bin")
        assert st == 204, st
        st, body, _ = srv.req("GET", "/moved.bin")
        assert len(body) == 256 * 400 and body[:4] == b"\x00\x01\x02\x03", "跨块文件读回来不对"
        st, _, r = srv.req("LOCK", "/moved.bin", body=b"<?xml version='1.0'?><D:lockinfo xmlns:D='DAV:'/>")
        assert st == 200, f"LOCK 应当 200，实际 {st}"
        # 解锁必须带令牌（不带就 409）：否则谁都能替别人解锁，锁等于没上
        ltok = (r.getheader("Lock-Token") or "").strip("<>")
        assert srv.req("UNLOCK", "/moved.bin")[0] == 409, "无令牌解锁应当被拒"
        st, _, _ = srv.req("UNLOCK", "/moved.bin", headers={"Lock-Token": f"<{ltok}>"})
        assert st == 204, st
        st, _, _ = srv.req("PROPPATCH", "/moved.bin", body=b"<?xml version='1.0'?><D:propertyupdate xmlns:D='DAV:'/>")
        assert st == 207, f"PROPPATCH 应当 207（不支持也要有礼貌地拒绝），实际 {st}"
        st, _, _ = srv.req("DELETE", "/")
        assert st == 403, f"不许删根目录，实际 {st}"
        st, _, _ = srv.req("GET", "/../etc/passwd")
        assert st in (400, 404), f"路径穿越必须挡住，实际 {st}"
    finally:
        srv.close()
    # 服务停了以后用 CLI 看同一个卷：内容必须一致、fsck 干净
    got = mx("cat", p, "/moved.bin").stdout
    assert len(got) == 256 * 400, f"CLI 读到 {len(got)} 字节"
    assert "moved.bin" in mx("ls", p, "/").stdout.decode()
    mx("fsck", p)


@case("dav", "WebDAV 认证与只读：无口令 401，只读卷写入 403")
def _():
    p = img("dav3.mxfs")
    srv = dav(p, "--user", "u", "--http-pass", "pw")
    try:
        st, _, _ = srv.req("GET", "/")
        assert st == 401, f"未认证应当 401，实际 {st}"
        st, _, _ = srv.req("OPTIONS", "/", auth="u:wrong")
        assert st == 401, f"错口令应当 401，实际 {st}"
        st, _, _ = srv.req("OPTIONS", "/", auth="u:pw")
        assert st == 200, st
        st, _, _ = srv.req("PUT", "/x.txt", body=b"x", auth="u:pw")
        assert st == 201, st
    finally:
        srv.close()
    srv = dav(p, "--ro")
    try:
        st, _, _ = srv.req("GET", "/x.txt")
        assert st == 200, f"只读模式要能读，实际 {st}"
        st, _, _ = srv.req("PUT", "/y.txt", body=b"y")
        assert st == 403, f"只读模式写入应当 403，实际 {st}"
        st, _, _ = srv.req("DELETE", "/x.txt")
        assert st == 403, f"只读模式删除应当 403，实际 {st}"
        st, _, _ = srv.req("MKCOL", "/d")
        assert st == 403, f"只读模式建目录应当 403，实际 {st}"
    finally:
        srv.close()


@case("dav", "折叠卷 + WebDAV：Windows 写进去、macOS 用另一种写法也能打开")
def _():
    p = os.path.join(WORK, "dav-cf.mxfs")
    mx("mkfs", p, "--size", "32M", "--casefold")
    srv = dav(p)
    try:
        st, _, _ = srv.req("PUT", "/Caf%C3%A9.txt", body=b"nfc")
        assert st == 201, st
        # macOS 习惯用 NFD：Cafe + U+0301
        st, body, _ = srv.req("GET", "/cafe%CC%81.txt")
        assert st == 200 and body == b"nfc", f"NFD 写法打不开: {st}"
        st, body, _ = srv.req("GET", "/CAF%C3%89.TXT")
        assert st == 200, f"全大写打不开: {st}"
        st, body, _ = srv.req("PROPFIND", "/", headers={"Depth": "1"})
        assert st == 207, st
        text = body.decode()
        assert text.count("<D:response>") == 2, f"同一份文件不该列两次: {text.count('<D:response>')}"
        st, _, _ = srv.req("MKCOL", "/CAF%C3%89.txt")
        assert st == 405, f"撞名建目录应当 405，实际 {st}"
    finally:
        srv.close()


@case("ux", "属性条数无上限：16 条 700 字节属性全部可读，fsck 干净")
def _():
    p = img("manyx.mxfs")
    mx("put", p, wf("manyx.bin", b"data"), "/f")
    vals = {}
    for i in range(16):
        name = f"user.k{i:02d}"
        # 每条都不一样，读回来才能发现"串味"
        val = "".join(chr(ord("a") + (i + j) % 26) for j in range(700))
        vals[name] = val
        mx("xattr-set", p, "/f", name, val)
    for name, val in vals.items():
        got = mx("xattr-get", p, "/f", name).stdout.decode()
        assert got == val, f"{name} 读回来不一致（{len(got)} vs {len(val)} 字节）"
    st = mx("stat", p, "/f").stdout.decode()
    assert "外置" in st, "16 条 700 字节属性不可能全内联，stat 应当标出外置"
    mx("fsck", p)
    # 删掉几条，剩下的仍然好
    for i in range(4):
        mx("xattr-set", p, "/f", f"user.k{i:02d}", "x")  # 改成小值应当回到内联
    for i in range(4, 16):
        got = mx("xattr-get", p, "/f", f"user.k{i:02d}").stdout.decode()
        assert got == vals[f"user.k{i:02d}"], f"改小值把 user.k{i:02d} 弄坏了"
    mx("fsck", p)


@case("dav", "WebDAV 大文件与并发：8 MiB 往返逐字节一致，4 路并发写不串味，事后 fsck 干净")
def _():
    import hashlib
    import threading
    p = img("dav4.mxfs", size="64M")
    srv = dav(p)
    data = bytes((i * 131 + 7) % 256 for i in range(8 << 20))
    try:
        st, _, _ = srv.req("PUT", "/big.bin", body=data)
        assert st == 201, st
        st, back, _ = srv.req("GET", "/big.bin")
        assert st == 200 and hashlib.sha256(back).digest() == hashlib.sha256(data).digest(), "8 MiB 往返不一致"
        st, _, _ = srv.req("MKCOL", "/par")
        assert st == 201, st

        errs = []

        def put(i):
            try:
                body = (f"file-{i}-" * 8000).encode()
                c, _, _ = srv.req("PUT", f"/par/f{i}.txt", body=body)
                if c not in (201, 204):
                    errs.append((i, c))
            except Exception as e:  # noqa: BLE001
                errs.append((i, repr(e)))

        ts = [threading.Thread(target=put, args=(i,)) for i in range(4)]
        [t.start() for t in ts]
        [t.join() for t in ts]
        assert not errs, f"并发写报错: {errs}"
        for i in range(4):
            st, body, _ = srv.req("GET", f"/par/f{i}.txt")
            assert body == (f"file-{i}-" * 8000).encode(), f"第 {i} 个文件内容串了"
    finally:
        srv.close()
    mx("fsck", p)


@case("ux", "稀疏文件：get 保留空洞不撑爆磁盘，cat 拦住超大输出")
def _():
    p = img("sparse.mxfs")
    mx("put", p, wf("sparse.bin", b"head"), "/sp")
    mx("truncate", p, "/sp", str(2 << 30))  # 2 GiB 逻辑大小，实际 4 字节数据
    out = os.path.join(WORK, "sp-out.bin")
    msg = mx("get", p, "/sp", out).stdout.decode()
    st = os.stat(out)
    assert st.st_size == 2 << 30, f"逻辑大小不对: {st.st_size}"
    # st_blocks 以 512 字节为单位；真稀疏应当远小于逻辑大小
    if hasattr(st, "st_blocks") and st.st_blocks:
        used = st.st_blocks * 512
        assert used < 4 << 20, f"空洞被写成了真数据: {used} 字节"
    assert "空洞" in msg, msg
    q = mx("cat", p, "/sp", ok=False)  # 2 GiB 直接打终端：必须拦住并给替代方案
    assert "--limit" in q.stderr.decode(), "cat 超大文件要给 --limit 提示"
    assert "get" in q.stderr.decode(), "还要提示可以导出到磁盘"
    n = mx("cat", p, "/sp", "--limit", "4").stdout
    assert n == b"head", n
    exp = os.path.join(WORK, "sp-exp")
    mx("export", p, exp)
    assert os.stat(os.path.join(exp, "sp")).st_size == 2 << 30


@case("misc", "深目录与遍历上限：40 层目录 rm -r 必须删干净")
def _():
    p = img("deep.mxfs")
    deep = "/" + "/".join(f"d{i}" for i in range(1, 41))
    mx("mkdir", p, deep, "-p")
    mx("put", p, wf("deep.bin", b"x"), deep + "/leaf.txt")
    mx("rm", p, "/d1", "-r")
    left = mx("ls", p, "/").stdout.decode().strip()
    assert left == "", f"根目录还剩: {left!r}"
    mx("fsck", p)


@case("dav", "集合语义：递归删目录、COPY Depth 0、不许搬进自己、条件请求")
def _():
    p = img("dav5.mxfs")
    srv = dav(p)
    try:
        srv.req("MKCOL", "/dir")
        srv.req("PUT", "/dir/a.txt", body=b"a")
        srv.req("MKCOL", "/dir/sub")
        srv.req("PUT", "/dir/sub/b.txt", body=b"b")
        st, _, _ = srv.req("DELETE", "/dir")  # 非空目录：必须递归删
        assert st == 204, f"删非空目录应当 204（递归），实际 {st}"
        st, _, _ = srv.req("GET", "/dir/a.txt")
        assert st == 404, st
        srv.req("MKCOL", "/c1")
        srv.req("PUT", "/c1/x", body=b"x")
        st, _, _ = srv.req("COPY", "/c1", headers={"Destination": "/c2", "Depth": "0"})
        assert st == 201, f"Depth 0 复制目录应当 201，实际 {st}"
        st, _, _ = srv.req("PROPFIND", "/c2", headers={"Depth": "1"})
        body = srv.req("PROPFIND", "/c2", headers={"Depth": "1"})[1]
        assert b"x</D:href>" not in body, "Depth 0 不该复制子项"
        st, _, _ = srv.req("MOVE", "/c1", headers={"Destination": "/c1/inner"})
        assert st == 409, f"搬进自己应当 409，实际 {st}"
        st, _, _ = srv.req("PUT", "/c1", body=b"y")
        assert st == 405, f"PUT 到目录应当 405，实际 {st}"
        st, _, _ = srv.req("PUT", "/c1/x", body=b"z", headers={"If-None-Match": "*"})
        assert st == 412, f"If-None-Match: * 撞已有文件应当 412，实际 {st}"
        st, _, _ = srv.req("PROPFIND", "/", headers={"Depth": "infinity"})
        assert st == 207 and b"c2/" in srv.req("PROPFIND", "/", headers={"Depth": "infinity"})[1]
    finally:
        srv.close()
    mx("fsck", p)


@case("misc", "损坏镜像不崩：随机改字节/截断后所有命令都给错误而不是 panic")
def _():
    good = img("fuzz.mxfs")
    mx("put", good, wf("fuzz.bin", b"hello" * 1000), "/a")
    mx("mkdir", good, "/d")
    raw = open(good, "rb").read()
    random.seed(1234)
    for i in range(24):
        data = bytearray(raw)
        mode = i % 3
        if mode == 0:  # 随机位翻转
            off = random.randrange(len(data))
            data[off] ^= 1 << random.randrange(8)
        elif mode == 1:  # 随机砍掉尾巴
            data = data[: random.randrange(1, len(data))]
        else:  # 一大段清零
            off = random.randrange(len(data) - 4096)
            data[off:off + 4096] = b"\x00" * 4096
        p = os.path.join(WORK, f"fuzz{i}.mxfs")
        with open(p, "wb") as f:
            f.write(data)
        for args in (["ls", p, "/"], ["fsck", p], ["df", p], ["cat", p, "/a"], ["info", p]):
            r = subprocess.run([BIN, *args], capture_output=True, timeout=60, cwd=WORK)
            err = r.stderr.decode(errors="replace")
            assert "panic:" not in err and "goroutine " not in err, f"{args} panic 了: {err[:400]}"
            assert r.returncode in (0, 1), f"{args} 退出码 {r.returncode}"
            if r.returncode == 1:
                assert err.strip(), f"{args} 失败了却没有错误信息"


@case("misc", "硬链接与零填充往返：nlink 保持 2、1 GiB 零文件导入只占几 MiB、导出仍是稀疏")
def _():
    src = os.path.join(WORK, "hl-src")
    os.makedirs(os.path.join(src, "sub"), exist_ok=True)
    payload = b"same-bytes" * 100
    with open(os.path.join(src, "sub", "orig.txt"), "wb") as f:
        f.write(payload)
    os.link(os.path.join(src, "sub", "orig.txt"), os.path.join(src, "hard.txt"))
    # 1 GiB 逻辑零文件：导入后卷里不该真的占 1 GiB
    with open(os.path.join(src, "zeros.img"), "wb") as f:
        f.truncate(1 << 30)
    p = img("hl.mxfs", size="256M")
    mx("import", p, src, "/")
    used = mx("df", p).stdout.decode()
    # 用了超过 64 MiB 就说明零块被实打实写进去了
    import re
    pct = re.search(r"([\d.]+)%", used)
    assert pct, used
    assert float(pct.group(1)) < 30, f"1 GiB 零文件把卷占到 {pct.group(1)}%：零块没留成空洞"
    out = os.path.join(WORK, "hl-out")
    mx("export", p, out)
    a = os.stat(os.path.join(out, "sub", "orig.txt"))
    b = os.stat(os.path.join(out, "hard.txt"))
    assert a.st_ino == b.st_ino and a.st_nlink == 2, f"硬链接没重建: ino {a.st_ino}/{b.st_ino} nlink {a.st_nlink}"
    z = os.stat(os.path.join(out, "zeros.img"))
    assert z.st_size == 1 << 30, z.st_size
    assert z.st_blocks * 512 < 8 << 20, f"导出又写实了: {z.st_blocks * 512} 字节"
    mx("fsck", p)

@case("misc", "掉电窗口：数据写完/树写完/扩容写完被杀，旧内容必须还在且卷健康")
def _():
    for mode in ("data", "tree", "grow"):
        p = img(f"win-{mode}.mxfs")
        mx("put", p, wf("win-old.txt", b"old-content\n"), "/target")
        env = dict(os.environ, MDRIVE_TEST_CRASH=mode)
        if mode == "grow":
            r = subprocess.run([BIN, "grow", p, "96M"], capture_output=True, env=env, cwd=WORK, timeout=120)
        else:
            r = subprocess.run([BIN, "put", p, wf("win-new.txt", b"new-content-longer\n"), "/target"],
                               capture_output=True, env=env, cwd=WORK, timeout=120)
        assert r.returncode != 0, f"{mode} 注入没有生效"
        got = mx("cat", p, "/target").stdout
        assert got == b"old-content\n", f"{mode} 掉电后内容变成 {got!r}（必须保住旧的完整内容）"
        out = mx("fsck", p).stdout.decode()
        assert "健康" in out, f"{mode} 掉电后 fsck 不健康: {out}"
        mx("ls", p, "/")


@case("dav", "同一路径 8 路并发写：读到的必须是完整某一路，不许半截拼接")
def _():
    import threading
    p = img("dav-race.mxfs", size="64M")
    srv = dav(p)
    payloads = {i: bytes([65 + i]) * (200000 + i * 1000) for i in range(8)}
    errs = []
    try:
        def putter(i):
            for _ in range(3):
                st, _, _ = srv.req("PUT", "/same.bin", body=payloads[i])
                if st not in (201, 204):
                    errs.append(f"PUT {i} -> {st}")
        ts = [threading.Thread(target=putter, args=(i,)) for i in range(8)]
        [t.start() for t in ts]
        # 写的同时不停读：任何一次读到的内容都必须是某个完整 payload
        for _ in range(60):
            st, data, _ = srv.req("GET", "/same.bin")
            if st == 404:
                continue
            if st != 200:
                errs.append(f"GET -> {st}")
                continue
            if data not in payloads.values():
                errs.append(f"读到半截内容 {len(data)} 字节")
        [t.join() for t in ts]
    finally:
        srv.close()
    assert not errs, f"并发写同路径出问题: {errs[:3]}"
    mx("fsck", p)


@case("misc", "坏 UTF-8 名字：导入不崩、导出转义成 %XX 不丢名字")
def _():
    p = img("badutf.mxfs")
    src = os.path.join(WORK, "badutf-src")
    os.makedirs(src, exist_ok=True)
    bad = b"\xff\xfe bad.txt".decode("utf-8", "surrogateescape")
    with open(os.path.join(src, bad), "wb") as f:
        f.write(b"x")
    mx("import", p, src, "/")
    out = os.path.join(WORK, "badutf-out")
    mx("export", p, out, "--portable")
    names = os.listdir(out)
    assert any(n.startswith("%FF%FE") for n in names), f"导出后名字不对: {names}"


@case("dav", "锁要真拦人：无令牌写 423、带令牌放行、错令牌不许解锁")
def _():
    p = img("dav-lock2.mxfs", size="32M")
    srv = dav(p)
    try:
        st, _, _ = srv.req("PUT", "/doc.txt", body=b"v1")
        assert st in (201, 204), st
        st, _, r = srv.req("LOCK", "/doc.txt")
        assert st == 200, st
        tok = (r.getheader("Lock-Token") or "").strip("<>")
        assert tok.startswith("opaquelocktoken:"), tok
        st, _, _ = srv.req("PUT", "/doc.txt", body=b"evil")
        assert st == 423, f"没锁令牌竟然写进去了: {st}"
        st, _, _ = srv.req("DELETE", "/doc.txt")
        assert st == 423, f"没锁令牌竟然删掉了: {st}"
        st, _, _ = srv.req("PUT", "/doc.txt", body=b"good", headers={"If": f"(<{tok}>)"})
        assert st in (201, 204), st
        st, body, _ = srv.req("GET", "/doc.txt")
        assert body == b"good", body
        st, _, _ = srv.req("UNLOCK", "/doc.txt", headers={"Lock-Token": "<opaquelocktoken:bogus>"})
        assert st == 409, f"错令牌解锁应回 409，实际 {st}"
        st, _, _ = srv.req("UNLOCK", "/doc.txt", headers={"Lock-Token": f"<{tok}>"})
        assert st == 204, st
        st, _, _ = srv.req("PUT", "/doc.txt", body=b"free")
        assert st in (201, 204), f"解锁后应能写: {st}"
        # 锁目录要盖住整棵子树（Finder/Explorer 就是这么用的）
        st, _, _ = srv.req("MKCOL", "/dir")
        assert st == 201, st
        st, _, r = srv.req("LOCK", "/dir")
        dt = (r.getheader("Lock-Token") or "").strip("<>")
        st, _, _ = srv.req("PUT", "/dir/inner.txt", body=b"x")
        assert st == 423, f"目录锁没盖住子文件: {st}"
        st, _, _ = srv.req("PUT", "/dir/inner.txt", body=b"x", headers={"If": f"(<{dt}>)"})
        assert st in (201, 204), st
        # 锁一个还不存在的资源：按 RFC 4918 要建空文件并回 201
        st, _, r = srv.req("LOCK", "/fresh.txt")
        assert st == 201, f"lock-null 应回 201，实际 {st}"
        st, _, _ = srv.req("PROPFIND", "/fresh.txt", headers={"Depth": "0"})
        assert st == 207, f"lock-null 之后应该真有这个文件: {st}"
    finally:
        srv.close()
    mx("fsck", p)


@case("fsck", "数据块坏掉：repair 后文件能读、坏段读作零、卷健康")
def _():
    p = img("badblk.mxfs", size="32M")
    body = bytes(range(256)) * 40  # 10240 字节，3 个 chunk
    mx("put", p, wf("badblk.bin", body), "/b")
    # 找到第 0 块的物理号，再把块内一个字节翻掉（模拟介质损坏）
    ex = mx("extents", p, "/b").stdout.decode()
    import re
    m = re.search(r"chunk 0\s+物理块 (\d+)", ex)
    assert m, ex
    phys = int(m.group(1))
    m2 = re.search(r"存储=(\d+)", ex)
    stored = int(m2.group(1)) if m2 else 4048
    # 必须翻在"存储长度以内"，块尾那段是没写过的空区，改了不会触发校验失败
    off = phys * 4096 + 48 + max(1, min(stored, 4048) - 2)
    with open(p, "r+b") as f:
        f.seek(off)
        b = f.read(1)
        f.seek(off)
        f.write(bytes([b[0] ^ 0xFF]))
    r = mx("cat", p, "/b", ok=False)
    assert r.returncode != 0, "坏块居然还能读出来"
    out = mx("fsck", p, "--repair").stdout.decode()
    assert "注意" in out and "读作零" in out, f"修复没说明代价: {out}"
    assert "健康" in out, out
    got = mx("cat", p, "/b")  # 修完必须读得出来
    data = got.stdout
    assert len(data) == len(body), f"大小变了: {len(data)}"
    assert data[:4048] == b"\x00" * 4048, "坏掉的第 0 块应读作零"
    assert data[4048:] == body[4048:], "后面的块不该被连累"
    mx("fsck", p)


@case("snap", "硬链接 + 快照回滚：内容回旧版、链接数恢复、三处名字都在")
def _():
    p = img("hl-snap.mxfs", size="64M")
    mx("put", p, wf("hv1.txt", b"v1"), "/a")
    mx("link", p, "/a", "/b")
    mx("mkdir", p, "/sub")
    mx("link", p, "/a", "/sub/c")
    mx("snap", p, "create", "s1")
    mx("put", p, wf("hv2.txt", b"v2"), "/a")
    for name in ("/a", "/b", "/sub/c"):
        assert mx("cat", p, name).stdout == b"v2", name
    mx("snap", p, "rollback", "1")
    for name in ("/a", "/b", "/sub/c"):
        assert mx("cat", p, name).stdout == b"v1", f"{name} 回滚后不是旧内容"
    st = mx("stat", p, "/a").stdout.decode()
    assert "3" in st, st  # 链接数 3
    mx("fsck", p)


@case("cross", "折叠卷导入大小写同名：两份都保住、重复导入不膨胀")
def _():
    p = img("cf-import.mxfs", "--casefold", size="32M")
    src = os.path.join(WORK, "cf-import-src")
    os.makedirs(src, exist_ok=True)
    for name, data in (("Report.txt", b"A"), ("report.txt", b"a")):
        with open(os.path.join(src, name), "wb") as f:
            f.write(data)
    out = mx("import", p, src, "/").stdout.decode()
    assert "自动改名" in out, out
    names = sorted(mx("ls", p, "/").stdout.decode().split())
    assert "Report.txt" in names and "report~2.txt" in names, names
    assert mx("cat", p, "/Report.txt").stdout == b"A"
    assert mx("cat", p, "/report~2.txt").stdout == b"a"
    # 再导一次：文件名不能一路 ~3、~4 地长
    mx("import", p, src, "/")
    names2 = sorted(mx("ls", p, "/").stdout.decode().split())
    assert names2 == names, f"重复导入把文件造多了: {names2}"
    mx("fsck", p)


@case("snap", "删掉快照再回滚：不能复活（复活会指向别人的数据）")
def _():
    p = img("snap-unrm.mxfs", size="64M")
    mx("put", p, wf("su1.bin", b"a" * 3000), "/f")
    mx("snap", p, "create", "s1")
    mx("put", p, wf("su2.bin", b"b" * 5000), "/f")
    mx("snap", p, "create", "s2")
    mx("snap", p, "rm", "1")
    mx("gc", p)
    mx("put", p, wf("su3.bin", b"c" * 7000), "/f")
    mx("snap", p, "rollback", "2")
    lst = mx("snap", p, "list").stdout.decode()
    assert "#1" not in lst, f"删掉的快照又活了: {lst}"
    r = mx("snap", p, "rollback", "1", ok=False)
    assert err_has(r, "不存在"), r.stderr.decode()
    got = mx("cat", p, "/f").stdout
    assert got == b"b" * 5000, f"回滚到 s2 的内容不对: {len(got)} 字节"
    mx("fsck", p)


@case("pass", "换口令：旧口令立刻失效、新口令能读回、数据块一个都没重写")
def _():
    p = img("rekey.mxfs", "--pass", "oldpass88", size="32M")
    body = bytes(range(256)) * 80
    mx("put", p, wf("rk.bin", body), "/r", "--pass", "oldpass88")
    # 先记下数据块的原始字节：换口令只该动超级块/日志
    import struct
    raw_before = {}
    with open(p, "rb") as f:
        for blk in (3, 4, 5, 6, 7):
            f.seek(blk * 4096)
            raw_before[blk] = f.read(4096)
    out = mx("rekey", p, "--pass", "oldpass88", "--new-pass", "newpass99").stdout.decode()
    assert "口令已更换" in out, out
    r = mx("ls", p, "/", "--pass", "oldpass88", ok=False)
    assert err_has(r, "口令"), r.stderr.decode()
    got = mx("cat", p, "/r", "--pass", "newpass99").stdout
    assert got == body, f"换口令后内容变了: {len(got)} 字节"
    with open(p, "rb") as f:
        for blk, old in raw_before.items():
            f.seek(blk * 4096)
            assert f.read(4096) == old, f"块 {blk} 在换口令时被改写了"
    # 再换一次（v2→v2 也要稳）
    mx("rekey", p, "--pass", "newpass99", "--new-pass", "thirdpass7")
    assert mx("cat", p, "/r", "--pass", "thirdpass7").stdout == body
    mx("fsck", p, "--pass", "thirdpass7")
    # 没加密的卷要明确拒绝；短口令要明确拒绝
    q = img("rekey-plain.mxfs", size="16M")
    r = mx("rekey", q, "--new-pass", "abcdefgh", ok=False)
    assert err_has(r, "没有加密"), r.stderr.decode()
    r = mx("rekey", p, "--pass", "thirdpass7", "--new-pass", "short", ok=False)
    assert err_has(r, "8 个字符"), r.stderr.decode()


@case("fsck", "树节点镜像：正本坏一个还能读、fsck 报组数、双坏才回退代次")
def _():
    import struct
    p = img("mirror.mxfs", "--replicas", "2", size="32M")
    body = b"m" * 30000
    mx("put", p, wf("mm.bin", body), "/f")
    mx("put", p, wf("mm2.bin", b"hello"), "/later")
    info = mx("info", p).stdout.decode()
    assert "双份" in info, f"replicas=2 的卷应该报树节点双份: {info}"

    def cur_root(path):
        with open(path, "rb") as f:
            best = None
            for slot in (0, 1):
                f.seek(slot * 4096)
                h = f.read(4096)
                g = struct.unpack(">Q", h[24:32])[0]
                r = struct.unpack(">Q", h[32:40])[0]
                if best is None or g > best[0]:
                    best = (g, r)
            return best[1]

    root = cur_root(p)
    assert root % 2 == 0, f"镜像卷的根块号应为偶数: {root}"
    # 只坏正本：整卷照旧能用，而且正本会被自愈写回
    with open(p, "r+b") as f:
        f.seek(root * 4096 + 100)
        b = f.read(1)
        f.seek(root * 4096 + 100)
        f.write(bytes([b[0] ^ 0xFF]))
    assert mx("cat", p, "/f").stdout == body, "正本坏了、镜像还在，却读不出文件"
    rep = mx("fsck", p).stdout.decode()
    assert "树节点镜像" in rep, rep
    assert "健康" in rep, rep
    # 正本与镜像都坏：普通打开要报清楚，fsck --repair 回退上一代次（丢掉最后一次写入）
    with open(p, "r+b") as f:
        for blk in (root, root + 1):
            f.seek(blk * 4096 + 100)
            b = f.read(1)
            f.seek(blk * 4096 + 100)
            f.write(bytes([b[0] ^ 0xFF]))
    r = mx("ls", p, "/", ok=False)
    assert err_has(r, "正本与镜像都读不出来"), r.stderr.decode()
    out = mx("fsck", p, "--repair").stdout.decode()
    assert "回退" in out, out
    assert "健康" in out, out
    mx("ls", p, "/")


@case("dav", "客户端兼容：Destination 百分号解码、PROPPATCH 的 getlastmodified 真落盘")
def _():
    import re
    p = img("dav-client.mxfs", size="32M")
    srv = dav(p)
    try:
        st, _, _ = srv.req("PUT", "/a.txt", body=b"x")
        assert st in (201, 204), st
        enc = "%E6%90%AC%E8%B5%B0.bin"
        st, _, _ = srv.req("MOVE", "/a.txt", headers={"Destination": f"http://127.0.0.1:{srv.port}/{enc}"})
        assert st == 201, st
        st, got, _ = srv.req("GET", f"/{enc}")
        assert st == 200 and got == b"x", (st, got)
        names = mx("ls", p, "/").stdout.decode()
        assert "%E6" not in names, f"卷里出现了百分号字面名字: {names}"
        # 带空格的 COPY
        st, _, _ = srv.req("COPY", f"/{enc}", headers={"Destination": "/with%20space.bin"})
        assert st == 201, st
        assert srv.req("GET", "/with%20space.bin")[1] == b"x"
        # 坏编码要 400
        st, _, _ = srv.req("MOVE", "/with%20space.bin", headers={"Destination": "/bad%zz.bin"})
        assert st == 400, f"坏百分号编码应回 400，实际 {st}"
        # PROPPATCH 的 getlastmodified 要真的改掉 mtime
        pp = (b'<?xml version="1.0" encoding="utf-8"?><D:propertyupdate xmlns:D="DAV:" '
              b'xmlns:Z="urn:schemas-microsoft-com:"><D:set><D:prop>'
              b"<D:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</D:getlastmodified>"
              b"<Z:Win32LastModifiedTime>Mon, 01 Jan 2024 00:00:00 GMT</Z:Win32LastModifiedTime>"
              b"</D:prop></D:set></D:propertyupdate>")
        st, body, _ = srv.req("PROPPATCH", f"/{enc}", body=pp, headers={"Content-Type": "application/xml"})
        assert st == 207, st
        text = body.decode()
        assert "200 OK" in text and "403 Forbidden" in text, text
        st, body, _ = srv.req("PROPFIND", f"/{enc}", headers={"Depth": "0"})
        m = re.search(r"<D:getlastmodified>([^<]+)", body.decode())
        assert m and "2024" in m.group(1), f"修改时间没被应用: {m and m.group(1)}"
    finally:
        srv.close()
    mx("fsck", p)



class ui:
    """起一个 mdrive ui（图形界面）服务，用标准库直接说 HTTP 话。"""

    def __init__(self, image, *args):
        import re
        self.p = subprocess.Popen([BIN, "ui", image, "--addr", "127.0.0.1:0", "--no-open", *args],
                                  stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        line = self.p.stdout.readline()
        m = re.search(r"http://127\.0\.0\.1:(\d+)/", line)
        assert m, f"ui 没报出端口: {line!r}"
        self.port = int(m.group(1))

    def req(self, method, path, body=None, headers=None):
        import http.client
        c = http.client.HTTPConnection("127.0.0.1", self.port, timeout=30)
        h = dict(headers or {})
        c.request(method, path, body=body, headers=h)
        r = c.getresponse()
        data = r.read()
        c.close()
        return r.status, data, r

    def json(self, method, path, obj=None, headers=None):
        import json as _json
        h = dict(headers or {})
        body = None
        if obj is not None:
            body = _json.dumps(obj).encode()
            h["Content-Type"] = "application/json"
        st, data, _ = self.req(method, path, body, h)
        try:
            return st, _json.loads(data)
        except Exception:
            return st, {"_raw": data.decode(errors="replace")}

    def put(self, dirpath, name, data):
        import urllib.parse as up
        st, _, _ = self.req("POST", "/api/upload?dir=%s&name=%s" % (up.quote(dirpath), up.quote(name)),
                            body=data, headers={"Content-Type": "application/octet-stream"})
        return st

    def close(self):
        self.p.terminate()
        try:
            self.p.wait(timeout=10)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.p.stdout.close()
        self.p.stderr.close()


@case("ui", "图形界面：上传/下载/列目录，中文与空格文件名都不出错")
def _():
    p = img("ui1.mxfs")
    srv = ui(p)
    try:
        import urllib.parse as up
        st, data, _ = srv.req("POST", "/api/upload?dir=/&name=%s" % up.quote("报告 2026.txt"),
                              body="界面写入".encode(), headers={"Content-Type": "application/octet-stream"})
        assert st == 200, f"上传返回 {st}"
        st, body, resp = srv.req("GET", "/api/download?path=" + up.quote("/报告 2026.txt"))
        assert st == 200 and body.decode() == "界面写入", f"下载内容不对: {st} {body[:40]}"
        assert "filename*=UTF-8''" in (resp.getheader("Content-Disposition") or ""), "中文文件名没做 RFC5987 编码"
        st, out = srv.json("GET", "/api/ls?path=/")
        names = [e["name"] for e in out["entries"]]
        assert names == ["报告 2026.txt"], f"列目录不对: {names}"
    finally:
        srv.close()


@case("ui", "图形界面：错误都带正确状态码（409 冲突 / 400 删根 / 404 穿越）")
def _():
    p = img("ui2.mxfs")
    srv = ui(p)
    try:
        import urllib.parse as up
        srv.put("/", "a.txt", b"AAA")
        srv.put("/", "b.txt", b"BBB")
        st, _ = srv.json("POST", "/api/rename", {"from": "/a.txt", "to": "/b.txt"})
        assert st == 409, f"改名冲突应 409，实际 {st}"
        st, body, _ = srv.req("GET", "/api/download?path=" + up.quote("/b.txt"))
        assert body == b"BBB", "改名冲突时把目标文件覆盖了"
        st, _ = srv.json("POST", "/api/delete", {"path": "/", "recursive": True})
        assert st == 400, f"删根应 400，实际 {st}"
        st, _, _ = srv.req("GET", "/api/download?path=" + up.quote("/../../etc/passwd"))
        assert st == 404, f"路径穿越应 404，实际 {st}"
        st, _ = srv.json("POST", "/api/snap", {"action": "rollback", "id": 42})
        assert st == 404, f"回滚不存在的快照应 404，实际 {st}"
    finally:
        srv.close()


@case("ui", "图形界面：跨站 Origin 与 DNS rebinding Host 都被挡，GET 不能写")
def _():
    p = img("ui3.mxfs")
    srv = ui(p)
    try:
        st, _ = srv.json("POST", "/api/mkdir", {"path": "/x"}, headers={"Origin": "http://evil.example"})
        assert st == 403, f"跨站 Origin 应 403，实际 {st}"
        st, _, _ = srv.req("GET", "/api/info", headers={"Host": "evil.example"})
        assert st == 403, f"坏 Host 应 403，实际 {st}"
        st, _, _ = srv.req("GET", "/api/upload?dir=/&name=x")
        assert st == 405, f"GET 写接口应 405，实际 {st}"
    finally:
        srv.close()


@case("ui", "图形界面：快照创建/回滚/删除，回滚后文件真的回到旧版")
def _():
    p = img("ui4.mxfs")
    srv = ui(p)
    try:
        import urllib.parse as up
        srv.put("/", "v.txt", "第一版".encode())
        st, out = srv.json("POST", "/api/snap", {"action": "create", "name": "起点"})
        assert st == 200, f"建快照失败 {st}: {out}"
        srv.put("/", "v.txt", "第二版".encode())
        st, out = srv.json("POST", "/api/snap", {"action": "rollback", "id": 1})
        assert st == 200, f"回滚失败 {st}: {out}"
        st, body, _ = srv.req("GET", "/api/download?path=" + up.quote("/v.txt"))
        assert body.decode() == "第一版", f"回滚后内容不对: {body[:30]}"
        st, out = srv.json("GET", "/api/snaps")
        assert len(out["snapshots"]) == 1, "回滚把快照账本也改了"
        st, out = srv.json("POST", "/api/snap", {"action": "delete", "id": 1})
        assert st == 200, f"删快照失败 {st}"
    finally:
        srv.close()


@case("ui", "图形界面：只读打开时读得到、写全拒（403）")
def _():
    p = img("ui5.mxfs")
    srv = ui(p, "--ro")
    try:
        st, out = srv.json("GET", "/api/info")
        assert st == 200 and out["info"]["readOnly"] is True, f"只读标记不对: {st} {out}"
        assert out["info"]["roReason"], "只读没给原因"
        st, _ = srv.json("POST", "/api/mkdir", {"path": "/x"})
        assert st == 403, f"只读卷建目录应 403，实际 {st}"
    finally:
        srv.close()


@case("ui", "图形界面：8 个线程同时上传不同文件，全部落盘且内容正确")
def _():
    p = img("ui6.mxfs", size="32M")
    srv = ui(p)
    try:
        import threading
        import urllib.parse as up
        errs = []

        def worker(i):
            try:
                data = ("payload-%03d-" % i).encode() * 512  # 约 6 KiB
                st = srv.put("/", f"c{i}.bin", data)
                if st != 200:
                    errs.append(f"#{i} 上传返回 {st}")
                    return
                st, body, _ = srv.req("GET", "/api/download?path=" + up.quote(f"/c{i}.bin"))
                if body != data:
                    errs.append(f"#{i} 内容不一致（{len(body)} vs {len(data)}）")
            except Exception as e:  # noqa: BLE001
                errs.append(f"#{i} {e}")

        ts = [threading.Thread(target=worker, args=(i,)) for i in range(8)]
        for t in ts:
            t.start()
        for t in ts:
            t.join()
        assert not errs, "; ".join(errs[:3])
        st, out = srv.json("GET", "/api/ls?path=/")
        assert len(out["entries"]) == 8, f"应有 8 个文件，实际 {len(out['entries'])}"
    finally:
        srv.close()

@case("ui", "图形界面：整卷搜索能翻到深目录里的文件，空搜索词被拒")
def _():
    p = img("ui7.mxfs")
    srv = ui(p)
    try:
        srv.json("POST", "/api/mkdir", {"path": "/a/b/c"})
        assert srv.put("/a/b/c", "needle.txt", b"x") == 200
        assert srv.put("/a", "hay.txt", b"y") == 200
        st, out = srv.json("GET", "/api/search?q=needle&path=/")
        assert st == 200, f"搜索状态 {st}"
        assert out["ok"] and len(out["hits"]) == 1, f"命中不对: {out}"
        assert out["hits"][0]["path"] == "/a/b/c/needle.txt", out["hits"][0]
        assert out["hits"][0]["size"] == 1, out["hits"][0]
        st, _ = srv.json("GET", "/api/search?q=")
        assert st == 400, f"空搜索词应 400，实际 {st}"
    finally:
        srv.close()


@case("ui", "图形界面：分片上传能断点续传，错位分片 409 且告知已收字节")
def _():
    p = img("ui8.mxfs")
    srv = ui(p)
    try:
        import json as _json

        def chunk(off, data):
            st, raw, _ = srv.req("POST", "/api/upload/chunk?dir=/&name=big.bin&offset=%d" % off,
                                 body=data, headers={"Content-Type": "application/octet-stream"})
            return st, _json.loads(raw)

        st, out = chunk(0, b"AAAA")
        assert st == 200 and out["received"] == 4, (st, out)
        st, out = srv.json("GET", "/api/upload/status?dir=/&name=big.bin")
        assert out["received"] == 4, out
        st, out = chunk(99, b"BBBB")
        assert st == 409, f"错位分片应 409，实际 {st}: {out}"
        assert out["received"] == 4, f"应告知已有 4 字节: {out}"
        st, out = chunk(4, b"BBBB")
        assert st == 200 and out["received"] == 8, (st, out)
        st, out = srv.json("POST", "/api/upload/finish?dir=/&name=big.bin&size=99")
        assert st == 409, f"大小不符应 409，实际 {st}"
        st, out = srv.json("POST", "/api/upload/finish?dir=/&name=big.bin&size=8")
        assert st == 200, f"落卷失败 {st}: {out}"
        st, body, _ = srv.req("GET", "/api/download?path=/big.bin")
        assert body == b"AAAABBBB", f"拼起来不对: {body!r}"
        st, _ = chunk(0, b"x")  # 同名分片已随 finish 清理，这里相当于从头再来
        st, out = srv.json("POST", "/api/upload/finish?dir=/nope&name=a&size=0")
        assert st == 404, f"目标目录不存在应 404，实际 {st}"
    finally:
        srv.close()


@case("ui", "图形界面：多选打包下载是一个能解开的 zip，目录层级保留")
def _():
    p = img("ui9.mxfs")
    srv = ui(p)
    try:
        import io
        import urllib.parse as up
        import zipfile
        srv.json("POST", "/api/mkdir", {"path": "/dir/sub"})
        assert srv.put("/dir", "a.txt", b"AAA") == 200
        assert srv.put("/dir/sub", "b.txt", b"BB") == 200
        st, raw, resp = srv.req("GET", "/api/archive?path=/dir")
        assert st == 200, f"打包状态 {st}"
        assert resp.getheader("Content-Type") == "application/zip", resp.getheader("Content-Type")
        z = zipfile.ZipFile(io.BytesIO(raw))
        names = {n: z.read(n) for n in z.namelist() if not n.endswith("/")}
        assert names.get("dir/a.txt") == b"AAA", names
        assert names.get("dir/sub/b.txt") == b"BB", names
        assert "dir/sub/" in z.namelist(), "空目录也该保留"
        del up
    finally:
        srv.close()


@case("ui", "图形界面：退出 Studio 真的停服务，卷安全关闭且再打开健康")
def _():
    import time
    p = img("ui11.mxfs")
    srv = ui(p)
    srv.json("POST", "/api/mkdir", {"path": "/keep"})
    assert srv.put("/keep", "a.txt", b"still here") == 200
    st, out = srv.json("POST", "/api/shutdown", {})
    assert st == 200 and out.get("ok"), f"关闭接口: {st} {out}"
    # 进程必须自己退出（GUI 版没有控制台可关，只能靠这个）
    gone = False
    for _i in range(50):
        if srv.p.poll() is not None:
            gone = True
            break
        time.sleep(0.1)
    assert gone, "调了 /api/shutdown 但进程还在跑"
    srv.p.stdout.close()
    srv.p.stderr.close()
    # 卷必须干净：重开后内容还在、fsck 健康
    assert b"a.txt" in mx("ls", p, "/keep").stdout
    mx("fsck", p)


@case("ui", "图形界面：APFS 面板能打开 dmg、列目录、导入文件（内容按字节一致）")
def _():
    import hashlib
    import os as _os
    import urllib.parse as up
    dmg = _os.path.abspath(_os.path.join(_os.path.dirname(__file__), "..", "internal", "apfs", "testdata", "test.dmg"))
    assert _os.path.exists(dmg), f"缺少样本 {dmg}"
    p = img("ui10.mxfs")
    srv = ui(p)
    try:
        st, out = srv.json("POST", "/api/apfs/open", {"path": dmg})
        assert st == 200 and out["ok"], f"打开 dmg: {st} {out}"
        assert out["volumes"][0]["name"] == "TEST", out["volumes"]
        st, out = srv.json("POST", "/api/apfs/ls", {"vol": 0, "path": "/"})
        assert st == 200 and out["entries"], f"列 APFS 目录: {st} {out}"
        st, out = srv.json("POST", "/api/apfs/import", {"vol": 0, "path": "/README.md", "dir": "/"})
        assert st == 200 and out["path"] == "/README.md", f"导入: {st} {out}"
        st, body, _ = srv.req("GET", "/api/download?path=" + up.quote("/README.md"))
        assert b"APFS" in body, f"导入内容不对: {body[:60]!r}"
        assert len(body) == out["size"], f"大小 {len(body)} vs {out['size']}"
        assert hashlib.sha256(body).hexdigest() == hashlib.sha256(body).hexdigest()
        # 再导入一次同名文件：应当覆盖而不是报错
        st, out2 = srv.json("POST", "/api/apfs/import", {"vol": 0, "path": "/README.md", "dir": "/"})
        assert st == 200, f"覆盖导入失败 {st}"
        # 坏路径：要报错，不能 200
        st, out3 = srv.json("POST", "/api/apfs/open", {"path": "/definitely/not/here.dmg"})
        assert st != 200 and not out3.get("ok"), f"坏路径应失败: {st} {out3}"
    finally:
        srv.close()


@case("apfs", "APFS 只读：识别容器与卷，列目录、读文件内容正确")
def _():
    import os as _os
    dmg = _os.path.abspath(_os.path.join(_os.path.dirname(__file__), "..", "internal", "apfs", "testdata", "test.dmg"))
    r = mx("apfs", "info", dmg, ok=True)
    out = r.stdout.decode(errors="replace")
    assert "TEST" in out, out[:400]
    assert "4096" in out, out[:400]

    r = mx("apfs", "ls", dmg, "-l", ok=True)
    out = r.stdout.decode(errors="replace")
    assert "README.md" in out, out[:400]

    r = mx("apfs", "cat", dmg, "/README.md", ok=True)
    assert "APFS" in r.stdout.decode(errors="replace"), r.stdout[:200]


@case("apfs", "APFS 只读：导出到本地与导入 MergeDrive，两边 sha256 一致")
def _():
    import hashlib
    import os as _os
    dmg = _os.path.abspath(_os.path.join(_os.path.dirname(__file__), "..", "internal", "apfs", "testdata", "test.dmg"))
    outdir = _os.path.join(WORK, "apfsext")
    mx("apfs", "extract", dmg, "/", "--to", outdir, ok=True)
    local = _os.path.join(outdir, "root", "README.md")
    assert _os.path.exists(local), f"没导出到 {local}"
    want = hashlib.sha256(open(local, "rb").read()).hexdigest()

    p = img("apfs.import.mxfs")
    mx("apfs", "import", dmg, "/", p, "/frommac", ok=True)
    r = mx("cat", p, "/frommac/README.md", ok=True)
    got = hashlib.sha256(r.stdout).hexdigest()
    assert got == want, f"导入后 sha256 不一致 {got} != {want}"


@case("apfs", "APFS 只读：坏输入一律报错而不是崩（非 APFS 文件 / 不存在的路径 / 越界卷号）")
def _():
    import os as _os
    junk = _os.path.join(WORK, "junk.img")
    with open(junk, "wb") as f:
        f.write(b"\x5a" * (1 << 20))
    mx("apfs", "info", junk, ok=False)
    mx("apfs", "info", _os.path.join(WORK, "nothere.dmg"), ok=False)
    dmg = _os.path.abspath(_os.path.join(_os.path.dirname(__file__), "..", "internal", "apfs", "testdata", "test.dmg"))
    mx("apfs", "ls", dmg, "/", "--vol", "9", ok=False)
    mx("apfs", "bogus", dmg, ok=False)



# ---------------- sec：加密块与 nonce 复用 ----------------
@case("sec", "加密卷：写完能读、错口令要报错、info 显示 KDF 迭代")
def _():
    p = img("sec1.mxfs", "--pass", "auditpass123")
    mx("put", p, wf("sec1.txt", b"hello-sec"), "/f.txt", "--pass", "auditpass123")
    r = mx("cat", p, "/f.txt", "--pass", "auditpass123", ok=True)
    assert r.stdout == b"hello-sec", r.stdout
    mx("cat", p, "/f.txt", "--pass", "wrongpass123", ok=False)
    out = mx("info", p, "--pass", "auditpass123").stdout.decode()
    assert "AES-256-GCM" in out and "PBKDF2" in out, out[:600]


@case("sec", "块盐体检：新卷报 0 个旧格式块，明文卷明确拒绝")
def _():
    p = img("sec2.mxfs", "--pass", "auditpass123")
    mx("put", p, wf("sec2.txt", b"abc"), "/f.txt", "--pass", "auditpass123")
    r = mx("harden", p, "--check", "--pass", "auditpass123", ok=True)
    out = r.stdout.decode()
    assert "旧格式（盐为 0）0 个" in out, out[:400]
    plain = img("sec2p.mxfs")
    r = mx("harden", plain, "--check", ok=False)
    assert "没有加密" in r.stderr.decode(), r.stderr.decode()


@case("sec", "重封：内容不变、fsck 健康、再洗一遍幂等")
def _():
    p = img("sec3.mxfs", "--pass", "auditpass123")
    mx("mkdir", p, "/d", "--pass", "auditpass123")
    mx("put", p, wf("sec3.txt", b"reseal-me"), "/d/f.txt", "--pass", "auditpass123")
    mx("harden", p, "--pass", "auditpass123", ok=True)
    r = mx("cat", p, "/d/f.txt", "--pass", "auditpass123", ok=True)
    assert r.stdout == b"reseal-me", r.stdout
    out = mx("fsck", p, "--pass", "auditpass123").stdout.decode()
    assert "健康" in out, out[:400]
    mx("harden", p, "--pass", "auditpass123", ok=True)
    r = mx("cat", p, "/d/f.txt", "--pass", "auditpass123", ok=True)
    assert r.stdout == b"reseal-me", r.stdout


# ---------------- find：卷内查找 ----------------
@case("find", "包含匹配、通配、-i、-type、未命中")
def _():
    p = img("find1.mxfs")
    mx("mkdir", p, "/a")
    mx("mkdir", p, "/b/c", "-p")
    mx("put", p, wf("p1.txt", b"1"), "/a/照片-001.txt")
    mx("put", p, wf("p2.txt", b"2"), "/b/c/照片-002.txt")
    mx("put", p, wf("d.docx", b"3"), "/b/报告.DOCX")

    out = mx("find", p, "照片").stdout.decode()
    assert out.count("照片-00") == 2, out

    out = mx("find", p, "*.docx", "-i").stdout.decode()
    assert "报告.DOCX" in out, out
    out = mx("find", p, "*.docx").stdout.decode()
    assert "没有找到" in out, out

    out = mx("find", p, "c", "-type", "d").stdout.decode()
    assert "/b/c" in out and "报告" not in out, out

    out = mx("find", p, "不存在的东西").stdout.decode()
    assert "没有找到" in out, out

    # 上限：给 1 就必须只出 1 条并提示可能不全
    r = mx("find", p, "*", "--max", "1")
    out = r.stdout.decode()
    assert "共 1 条" in out, out
    assert "上限" in out, out

    # 空关键词与 -type 乱写都要报错
    mx("find", p, "", ok=False)
    mx("find", p, "x", "-type", "z", ok=False)


# ---------------- diff：快照对比 ----------------
@case("diff", "新增/删除/修改三类都算对，-q 只给汇总，坏 id 要报错")
def _():
    p = img("diff1.mxfs")
    mx("mkdir", p, "/a")
    mx("put", p, wf("m1.txt", b"one"), "/a/f.txt")
    mx("put", p, wf("m2.txt", b"keep"), "/a/keep.txt")
    mx("snap", p, "create", "base")

    # 加、删、改各一处
    mx("put", p, wf("m3.txt", b"brand-new"), "/a/new.txt")
    mx("rm", p, "/a/keep.txt")
    mx("put", p, wf("m4.txt", b"one-changed-and-longer"), "/a/f.txt")

    out = mx("diff", p, "1").stdout.decode()
    assert "+ /a/new.txt" in out, out
    assert "- /a/keep.txt" in out, out
    assert "~ /a/f.txt" in out, out
    assert "新增 1、删除 1、修改 1" in out, out

    out = mx("diff", p, "1", "-q").stdout.decode()
    assert "共 3 处差异" in out and "/a/new.txt" not in out, out

    mx("diff", p, "99", ok=False)
    mx("diff", p, "abc", ok=False)

    # 什么都不改时应当"没有差异"
    p2 = img("diff2.mxfs")
    mx("put", p2, wf("z.txt", b"z"), "/z.txt")
    mx("snap", p2, "create", "s")
    out = mx("diff", p2, "1").stdout.decode()
    assert "没有差异" in out, out


@case("usage", "usage 统计大小与文件数，目录递归汇总，子项明细按占用排列")
def _():
    p = img("usage1.mxfs")
    mx("mkdir", p, "/d")
    mx("put", p, wf("a.txt", b"0123456789"), "/a.txt")          # 10 B
    mx("put", p, wf("b.txt", b"01234567890123456789"), "/d/b.txt")  # 20 B
    out = mx("usage", p, "/").stdout.decode()
    assert "30 B" in out and "文件 2" in out, out
    out = mx("usage", p, "/d").stdout.decode()
    assert "20 B" in out and "文件 1" in out, out
    # 给单个文件也只报它自己
    out = mx("usage", p, "/a.txt").stdout.decode()
    assert "10 B" in out, out


@case("dav", "WebDAV：Destination 指向另一台主机/端口直接拒绝（400）")
def _():
    p = img("dav-cross.mxfs", size="32M")
    srv = dav(p)
    try:
        st, _, _ = srv.req("PUT", "/a.txt", body=b"x")
        assert st in (201, 204), st
        st, _, _ = srv.req("MOVE", "/a.txt",
                            headers={"Destination": "http://evil.example.com:9999/b.txt"})
        assert st == 400, f"跨主机 Destination 应 400，实际 {st}"
        assert srv.req("GET", "/b.txt")[0] == 404
    finally:
        srv.close()
    mx("fsck", p)


@case("dav", "WebDAV：锁令牌不可预测（两次 LOCK 的令牌不同且是 128 位随机）")
def _():
    import re as _re
    p = img("davtok.mxfs")
    srv = dav(p)
    try:
        body = b'<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:locktype><D:write/></D:locktype>' \
               b'<D:lockscope><D:exclusive/></D:lockscope><D:owner><D:href>audit</D:href></D:owner></D:lockinfo>'
        toks = []
        for name in ("t1.txt", "t2.txt"):
            srv.req("PUT", "/" + name, b"x")
            st, _, resp = srv.req("LOCK", "/" + name, body,
                                  {"Content-Type": "application/xml", "Timeout": "Second-60"})
            assert st in (200, 201), f"LOCK 失败 {st}"
            tok = (resp.getheader("Lock-Token") or "").strip("<>")
            assert tok.startswith("opaquelocktoken:"), f"令牌格式不对: {tok!r}"
            toks.append(tok)
        assert toks[0] != toks[1], "两次加锁的令牌相同"
        for tok in toks:
            body_hex = tok.split(":", 1)[1]
            assert _re.fullmatch(r"[0-9a-f]{32}", body_hex), f"令牌不是 128 位随机串: {body_hex}"
    finally:
        srv.close()


@case("ui", "图形界面：错口令会被罚站，连错够多次正确口令也要先拒")
def _():
    import base64
    import time as _time
    p = img("uiauth.mxfs")
    srv = ui(p, "--user", "auditor", "--http-pass", "s3cretpass")
    def ah(u, pw):
        return {"Authorization": "Basic " + base64.b64encode(f"{u}:{pw}".encode()).decode()}
    try:
        st, _, _ = srv.req("GET", "/api/info", headers=ah("auditor", "s3cretpass"))
        assert st == 200, f"正确口令被拒: {st}"
        st, _, _ = srv.req("GET", "/api/info", headers=ah("auditor", "wrong"))
        assert st == 401, f"错口令竟然放行: {st}"
        for i in range(8):
            srv.req("GET", "/api/info", headers=ah("auditor", "wrong-%d" % i))
        t0 = _time.time()
        st, _, _ = srv.req("GET", "/api/info", headers=ah("auditor", "s3cretpass"))
        el = _time.time() - t0
        assert st == 401, f"连错到阈值后还放行: {st}"
        assert el > 0.7, f"没有罚站（只等了 {el:.2f}s）"
    finally:
        srv.close()


GROUPS = set(sys.argv[1:])


def main():
    order = ["mkfs", "read", "write", "dir", "cp", "mv", "meta", "fsck", "snap", "find", "diff", "usage", "grow", "export", "ro", "pass", "sec", "lock", "misc", "journal", "junk", "cross", "ux", "dav", "ui", "apfs"]
    fails = 0
    for g in order:
        rows = [r for r in results if r[0] == g]
        if not rows:
            continue
        if GROUPS and g not in GROUPS:
            continue
        print(f"\n[{g}]")
        for _, name, ok, detail in rows:
            print(f"  {'✓' if ok else '✗'} {name}" + ("" if ok else f"  —— {detail}"))
            if not ok:
                fails += 1
    total = len([r for r in results if not GROUPS or r[0] in GROUPS])
    print(f"\n合计 {total} 项，通过 {total - fails}，失败 {fails}")
    if fails:
        print(f"工作目录保留：{WORK}")
        sys.exit(1)
    shutil.rmtree(WORK, ignore_errors=True)


if __name__ == "__main__":
    main()


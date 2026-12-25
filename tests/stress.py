#!/usr/bin/env python3
"""命令行随机压测：一边随机操作，一边用 Python 里的模型记账，最后导出整卷逐字节比对。

用法：python3 tests/stress.py [种子] [步数]
失败时退出码非 0，并打印出错的那一步——比"跑完看着没报错"可靠得多。
"""
import os
import random
import shutil
import subprocess
import sys
import tempfile

BIN = os.environ.get("MDRIVE", os.path.join(os.path.dirname(__file__), "..", "mdrive"))
BIN = os.path.abspath(BIN)


def run(*args, ok=True):
    p = subprocess.run([BIN, *args], capture_output=True)
    if ok and p.returncode != 0:
        raise SystemExit(f"命令失败: mdrive {' '.join(args)}\n{p.stderr.decode()}")
    return p


class Model:
    """path -> bytes 表示文件；path -> None 表示目录。"""

    def __init__(self):
        self.nodes = {"/": None}

    def is_dir(self, p):
        return self.nodes.get(p, "missing") is None

    def dirs(self):
        return [p for p, v in self.nodes.items() if v is None]

    def files(self):
        return [p for p, v in self.nodes.items() if isinstance(v, bytes)]

    def parent(self, p):
        return p.rsplit("/", 1)[0] or "/"

    def add_file(self, p, data):
        self.nodes[p] = data
        d = self.parent(p)
        while d not in self.nodes:
            self.nodes[d] = None
            d = self.parent(d)

    def add_dir(self, p):
        while p not in self.nodes:
            self.nodes[p] = None
            p = self.parent(p)

    def subtree(self, root):
        return [p for p in self.nodes if p == root or p.startswith(root + "/")]

    def drop(self, root):
        for p in self.subtree(root):
            del self.nodes[p]


def main():
    seed = int(sys.argv[1]) if len(sys.argv) > 1 else 1
    steps = int(sys.argv[2]) if len(sys.argv) > 2 else 200
    rnd = random.Random(seed)
    work = tempfile.mkdtemp(prefix=f"mdrive-stress{seed}-")
    img = os.path.join(work, "s.mxfs")
    model = Model()
    run("mkfs", img, "--size", "24M", "--label", f"压测{seed}")

    def new_path():
        d = rnd.choice(model.dirs())
        return (d.rstrip("/") + "/" + "n%d" % rnd.randrange(10000)), d

    def local(name, data):
        p = os.path.join(work, name)
        with open(p, "wb") as f:
            f.write(data)
        return p

    for step in range(steps):
        op = rnd.choice(["put", "put", "put", "cp", "cp", "cpr", "rm", "mv", "cat", "mkdir"])
        try:
            if op == "put":
                p, d = new_path()
                if p in model.nodes:
                    continue
                data = bytes(rnd.randrange(256) for _ in range(rnd.choice([0, 10, 500, 4048, 9000, 40000])))
                run("put", img, local("up.bin", data), p)
                model.add_file(p, data)
            elif op == "cp":
                files = model.files()
                if not files:
                    continue
                src = rnd.choice(files)
                p, _ = new_path()
                if p in model.nodes:
                    continue
                run("cp", img, src, p)
                model.add_file(p, model.nodes[src])
            elif op == "cpr":
                dirs = [d for d in model.dirs() if d != "/"]
                if not dirs:
                    continue
                src = rnd.choice(dirs)
                p, d = new_path()
                if p in model.nodes or p.startswith(src + "/") or src == p:
                    continue
                run("cp", img, src, p, "-r")
                model.add_dir(p)
                for q in model.subtree(src):
                    if q == src:
                        continue
                    model.nodes[p + q[len(src):]] = model.nodes[q]
            elif op == "rm":
                cands = [p for p in model.nodes if p != "/"]
                if not cands:
                    continue
                p = rnd.choice(cands)
                if model.is_dir(p):
                    run("rm", img, p, "-r")
                else:
                    run("rm", img, p, "-r")
                model.drop(p)
            elif op == "mv":
                cands = [p for p in model.nodes if p != "/"]
                if not cands:
                    continue
                src = rnd.choice(cands)
                p, _ = new_path()
                if p in model.nodes or p.startswith(src + "/"):
                    continue
                run("mv", img, src, p)
                moved = {q: model.nodes[q] for q in model.subtree(src)}
                model.drop(src)
                for q, v in moved.items():
                    model.nodes[p + q[len(src):]] = v
            elif op == "mkdir":
                p, _ = new_path()
                if p in model.nodes:
                    continue
                run("mkdir", img, p, "-p")
                model.add_dir(p)
            elif op == "cat":
                files = model.files()
                if not files:
                    continue
                p = rnd.choice(files)
                got = run("cat", img, p).stdout
                if got != model.nodes[p]:
                    raise SystemExit(f"第 {step} 步 cat {p} 内容不一致")
        except SystemExit as e:
            print(f"[种子 {seed}] 第 {step} 步 ({op}) 失败: {e}")
            print(f"工作目录保留: {work}")
            raise

        if step % 25 == 0:
            out = run("fsck", img).stdout.decode()
            if "健康" not in out:
                print(f"[种子 {seed}] 第 {step} 步 fsck 报错:\n{out}")
                print(f"工作目录保留: {work}")
                sys.exit(1)

    # 收尾：导出整卷，与模型逐字节比对
    exp = os.path.join(work, "export")
    run("export", img, exp)
    bad = 0
    for p, v in model.nodes.items():
        real = os.path.join(exp, p.lstrip("/"))
        if v is None:
            if not os.path.isdir(real):
                print(f"缺目录 {p}")
                bad += 1
        else:
            if not os.path.isfile(real):
                print(f"缺文件 {p}")
                bad += 1
                continue
            with open(real, "rb") as f:
                if f.read() != v:
                    print(f"内容不一致 {p}")
                    bad += 1
    out = run("fsck", img).stdout.decode()
    if "健康" not in out or bad:
        print(f"[种子 {seed}] 收尾失败（{bad} 处差异）\n{out}")
        print(f"工作目录保留: {work}")
        sys.exit(1)
    print(f"[种子 {seed}] {steps} 步全部通过，{len(model.files())} 个文件 / {len(model.dirs())} 个目录，fsck 健康")
    shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    main()

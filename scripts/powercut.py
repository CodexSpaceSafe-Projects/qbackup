#!/usr/bin/env python3
"""Reproduce a VM power cut and real ENOSPC using a private disposable ext4 disk.

This test contains no network adapter. The synthetic Quark responses are in
internal/cli/fault_test.go. The kernel needs built-in virtio_pci and ext4.
"""
import argparse
import gzip
import lzma
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import threading

ROOT = Path(__file__).resolve().parents[1]
INIT = b"""#!/bin/busybox sh
export PATH=/bin
/bin/busybox --install -s /bin
set -ex
mount -t devtmpfs devtmpfs /dev
mount -t proc proc /proc
mount -t sysfs sys /sys
if [ -f /virtio_blk.ko ]; then insmod /virtio_blk.ko; fi
mount -t ext4 /dev/vda /disk
mount -t tmpfs -o size=112k tmpfs /small
if grep -q 'qbmode=cut' /proc/cmdline; then
  QBACKUP_POWER_GUEST=cut /tests -test.run '^TestPowerGuest$' -test.v
else
  QBACKUP_POWER_GUEST=recover /tests -test.run '^TestPowerGuest$' -test.v
  mount -o remount,size=8m /small
  QBACKUP_POWER_GUEST=space /tests -test.run '^TestPowerGuest$' -test.v
  sync
  umount /disk
  echo QBACKUP-VM-DONE
  poweroff -f
fi
"""


def ramdisk(path, test, args):
    """Write a small newc archive without needing a host cpio or root."""
    data = bytearray()
    ino = 0

    def entry(name, mode=stat.S_IFREG | 0o755, body=b"", dev=(0, 0)):
        nonlocal ino
        ino += 1
        name = name.encode() + b"\0"
        fields = (ino, mode, 0, 0, 1, 0, len(body), 0, 0, *dev, len(name), 0)
        data.extend(b"070701" + b"".join(b"%08x" % v for v in fields) + name)
        data.extend(b"\0" * (-len(data) % 4))
        data.extend(body)
        data.extend(b"\0" * (-len(data) % 4))

    for name in ("dev", "bin", "proc", "sys", "disk", "small", "tmp"):
        entry(name, stat.S_IFDIR | 0o755)
    entry("dev/console", stat.S_IFCHR | 0o600, dev=(5, 1))
    entry("dev/null", stat.S_IFCHR | 0o666, dev=(1, 3))
    entry("bin/busybox", body=Path(args.busybox).read_bytes())
    if args.module:
        module = Path(args.module).read_bytes()
        if args.module.endswith(".xz"):
            module = lzma.decompress(module)
        entry("virtio_blk.ko", body=module)
    entry("tests", body=test.read_bytes())
    entry("init", body=INIT)
    entry("TRAILER!!!", 0)
    path.write_bytes(gzip.compress(data, compresslevel=1, mtime=0))


def boot(args, disk, initrd, mode):
    command = [args.qemu, "-machine", "pc,accel=tcg", "-cpu", "max", "-smp", "2",
               "-m", "512M", "-no-reboot", "-nodefaults", "-display", "none",
               "-nic", "none", "-monitor", "none", "-serial", "stdio",
               "-kernel", args.kernel, "-initrd", str(initrd),
               "-drive", f"file={disk},format=raw,if=virtio,cache=none",
               "-append", f"console=ttyS0 loglevel=4 panic=1 random.trust_cpu=on qbmode={mode}"]
    if args.bios:
        command.extend(["-bios", args.bios])
    if args.qemu_data:
        command.extend(["-L", args.qemu_data])
    seen = set()
    with subprocess.Popen(command, stdout=subprocess.PIPE, stdin=subprocess.DEVNULL,
                          stderr=subprocess.STDOUT, text=True, errors="replace") as vm:
        timeout = threading.Timer(180, vm.kill)
        timeout.start()
        try:
            for line in vm.stdout:
                print(line.rstrip(), flush=True)
                if "QBACKUP-CHECKPOINT-DURABLE" in line and mode == "cut":
                    vm.kill()  # No sync, guest shutdown or graceful QEMU exit.
                    seen.add("cut")
                    break
                for marker in ("RECOVERED-FIRST-RANGE", "ENOSPC-SAFE", "SPACE-RECOVERED", "VM-DONE"):
                    if "QBACKUP-" + marker in line:
                        seen.add(marker)
            code = vm.wait()
        finally:
            timeout.cancel()
            if vm.poll() is None:
                vm.kill()
    if mode == "cut" and seen == {"cut"} and code == -9:
        print("Guest lost power. Booting the same unclean disk.", flush=True)
    elif mode == "recover" and len(seen) == 4 and code == 0:
        print("PASS: power loss, WAL recovery, ENOSPC and resume", flush=True)
    else:
        raise SystemExit(f"Guest {mode} failed, exit={code}, markers={seen}")


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--kernel", required=True, help="Linux x86_64 bzImage")
    p.add_argument("--module", help="matching virtio_blk.ko[.xz] if not built in")
    p.add_argument("--busybox", default=shutil.which("busybox") or "/bin/busybox",
                   help="statically linked BusyBox")
    p.add_argument("--qemu", default="qemu-system-x86_64")
    p.add_argument("--bios")
    p.add_argument("--qemu-data")
    args = p.parse_args()
    (ROOT / "build").mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="vm-", dir=ROOT / "build") as tmp:
        disk = Path(tmp) / "disk.raw"
        test = Path(tmp) / "tests"
        initrd = Path(tmp) / "initrd.gz"
        with disk.open("xb") as fp:
            fp.truncate(96 << 20)
        subprocess.run(["mke2fs", "-q", "-t", "ext4", "-F", str(disk)], check=True)
        subprocess.run(["go", "test", "-c", "-o", str(test), "./internal/cli"], cwd=ROOT,
                       env=dict(os.environ, GOOS="linux", GOARCH="amd64", CGO_ENABLED="0"), check=True)
        ramdisk(initrd, test, args)
        for phase in ["cut", "recover"]:
            boot(args, disk, initrd, phase)


if __name__ == "__main__":
    main()

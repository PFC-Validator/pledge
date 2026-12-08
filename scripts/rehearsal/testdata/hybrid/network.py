"""Exercise the patched and stock daemons on a disposable loopback network."""
import base64
import hashlib
import json
from pathlib import Path
import socket
import subprocess
import sys
import time
from urllib.request import urlopen

if not __debug__:
    raise SystemExit("The quorum regression requires Python assertions; disable PYTHONOPTIMIZE.")

work = Path(sys.argv[1])
homes = [work / "net" / f"node{i}" for i in range(7)]
manifest = (work / "enrollment.json").read_bytes()
pin = hashlib.sha256(manifest).hexdigest()
activation = json.loads(manifest)["height"]
for home in homes:
    (home / "config/hybrid-checkpoint.json").write_bytes(manifest)
    config = home / "config/config.toml"
    config.write_text(f'hybrid_checkpoint_sha256 = "{pin}"\n' + config.read_text())
nodes = {}
sockets = [socket.socket() for _ in range(14)]
for sock in sockets:
    sock.bind(("127.0.0.1", 0))
ports = [sock.getsockname()[1] for sock in sockets]
ids = [subprocess.check_output([work / "classic", "show-node-id", "--home", home],
                               text=True).strip() for home in homes]
for sock in sockets:
    sock.close()


def start(i, binary):
    # The stock compatibility node reads its original Ed25519 key. Every hybrid
    # process reads the same two-reference descriptor, including after restart.
    cfg = homes[i] / "config/config.toml"
    old = 'priv_validator_key_file = "config/priv_validator_key.json"'
    refs = 'priv_validator_key_file = "config/priv_validator_key_refs.json"'
    text = cfg.read_text()
    assert text.count(old) + text.count(refs) == 1
    cfg.write_text(text.replace(old, refs) if binary == "hybrid" else text.replace(refs, old))
    peers = ",".join(f"{identity}@127.0.0.1:{ports[j]}" for j, identity in enumerate(ids) if j != i)
    with (work / f"node{i}.log").open("a") as log:
        nodes[i] = subprocess.Popen([
            work / binary, "start", "--home", homes[i], "--proxy_app", "persistent_kvstore",
            "--rpc.laddr", f"tcp://127.0.0.1:{ports[7+i]}",
            "--p2p.laddr", f"tcp://127.0.0.1:{ports[i]}", "--p2p.pex=false",
            "--p2p.persistent_peers", peers,
        ], stdout=log, stderr=subprocess.STDOUT)


def reject_start(i, pin_value, policy_bytes, message):
    config = homes[i] / "config/config.toml"
    checkpoint = homes[i] / "config/hybrid-checkpoint.json"
    original = config.read_text()
    try:
        config.write_text(original.replace(pin, pin_value))
        checkpoint.write_bytes(policy_bytes)
        result = subprocess.run([work / "hybrid", "start", "--home", homes[i],
                                 "--proxy_app", "persistent_kvstore",
                                 "--rpc.laddr", "tcp://127.0.0.1:0", "--p2p.laddr", "tcp://127.0.0.1:0",
                                 "--p2p.pex=false"], capture_output=True,
                                text=True, timeout=15)
        assert result.returncode != 0 and message in result.stderr + result.stdout, result.stderr
    finally:
        config.write_text(original)
        checkpoint.write_bytes(manifest)


def stop(i):
    proc = nodes.pop(i)
    proc.terminate()
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()


def query(i, path):
    with urlopen(f"http://127.0.0.1:{ports[7+i]}/{path}", timeout=2) as result:
        return json.load(result)["result"]


def wait_for(predicate, seconds=120):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        for i, proc in nodes.items():
            if proc.poll() is not None:
                raise RuntimeError(f"validator {i} exited with code {proc.returncode}")
        try:
            if predicate():
                return
        except (OSError, KeyError):
            pass
        time.sleep(.25)
    raise RuntimeError(f"network condition timed out after {seconds}s")


def height(i):
    return int(query(i, "status")["sync_info"]["latest_block_height"])


def commit(i, h):
    return query(i, f"commit?height={h}")["signed_header"]


def pairs(header):
    included = [s for s in header["commit"]["signatures"] if s["block_id_flag"] == 2]
    for s in included:
        assert len(base64.b64decode(s["signature"], validate=True)) == 64
    companions = [base64.b64decode(s.get("companion_signature") or "", validate=True) for s in included]
    assert all(len(sig) in (0, 3309) for sig in companions)
    return sum(bool(sig) for sig in companions)


try:
    reject_start(6, "", manifest, "requires a lowercase SHA-256")
    reject_start(6, "0" * 64, manifest, "SHA-256 mismatch")
    other = json.loads(manifest)
    other["chain_id"] = "other-" + other["chain_id"]
    foreign = json.dumps(other).encode()
    reject_start(6, hashlib.sha256(foreign).hexdigest(), foreign, "chain ID does not match")
    wrong_light = subprocess.run([work / "hybrid", "light", other["chain_id"],
                                  "--home", homes[6], "--home-dir", work / "foreign-light",
                                  "--laddr", "tcp://127.0.0.1:0"],
                                 capture_output=True, text=True, timeout=15)
    assert wrong_light.returncode != 0 and "chain ID does not match" in wrong_light.stderr + wrong_light.stdout
    print("Daemon rejected an absent pin, damaged checkpoint and foreign chain before consensus.", flush=True)
    for i in range(5):
        start(i, "hybrid" if i < 4 else "classic")
    wait_for(lambda: all(height(i) >= activation - 1 for i in range(5)))
    assert pairs(commit(0, activation - 1)) == 0

    def prevote_power(i, power):
        state = query(i, "consensus_state")["round_state"]
        return state["height/round/step"].startswith(f"{activation}/") and any(
            f" {power}/7 " in votes["prevotes_bit_array"] for votes in state["height_vote_set"])

    wait_for(lambda: prevote_power(0, 4) and prevote_power(4, 5))
    assert all(height(i) == activation - 1 for i in range(4))
    print(f"Four paired validators and one legacy validator committed height {activation - 1}; at height {activation} the patched node counted 4/7 prevotes and the legacy node counted 5/7.", flush=True)
    stop(4)
    start(5, "hybrid")
    wait_for(lambda: all(height(i) >= activation + 2 for i in nodes))
    first_paired_commit = commit(0, activation)
    assert pairs(first_paired_commit) == 5
    print(f"Five paired validators finalized activation height {activation}.", flush=True)
    for i in [4, 6]:
        start(i, "hybrid")
    wait_for(lambda: all(height(i) >= activation + 4 for i in range(7)))
    stop(0)
    alternate = manifest + b"\n"
    reject_start(0, hashlib.sha256(alternate).hexdigest(), alternate, "pin differs from stored state")
    print("Restart rejected a replacement pin against the retained state.", flush=True)
    start(0, "hybrid")
    target = height(1) + 2
    wait_for(lambda: all(height(i) >= target for i in range(7)))
    blocks = [query(i, f"block?height={target}")["block_id"]["hash"] for i in range(7)]
    assert len(set(blocks)) == 1
    assert commit(0, activation) == first_paired_commit
    for name, h in (("before", activation - 1), ("at", activation), ("after", activation + 1)):
        (work / f"header-{name}.json").write_text(json.dumps(commit(0, h)))
    stripped = commit(0, activation)
    signed = next(s for s in stripped["commit"]["signatures"] if s["block_id_flag"] == 2)
    del signed["companion_signature"]
    (work / "missing-pair.json").write_text(json.dumps(stripped))
    print(f"Seven nodes agreed at height {target} ({blocks[0]}). Restart preserved the five signature pairs at height {activation}.", flush=True)
except Exception:
    for i in sorted(nodes):
        log = (work / f"node{i}.log").read_text(errors="replace").splitlines()
        print(f"Last lines from validator {i}:", *log[-5:], sep="\n", file=sys.stderr)
    raise
finally:
    for i in list(nodes):
        stop(i)

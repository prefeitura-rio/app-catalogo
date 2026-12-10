# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
# Uso no CI: python3 -m scripts.promote_staging deploy|reload

from collections.abc import Generator
from contextlib import contextmanager
from dataclasses import dataclass
import json
import os
import re
import selectors
import subprocess
import sys
import time
from typing import Final

from scripts.staging_rollout import (
    DIGEST, HASH, HASH_LABEL, JSON, NAME, JSONObject, Refused, ReplicaSet, Rollout,
    Revision, candidate, controlled_by, field, images, replica_set, text, validate_reload,
)

KUBE: Final = ("kubectl", "--context=gke_rj-superapp-staging_us-central1_application", "-n", NAME)
ROLLOUT: Final = ("rollout.argoproj.io", NAME)


def kubectl(*args: str) -> str:
    result = subprocess.run(
        [*KUBE, "--request-timeout=15s", *args], stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL, text=True, timeout=20, check=False,
    )
    if result.returncode:
        raise Refused(f"kubectl {args[0]} falhou (código {result.returncode}).")
    return result.stdout


def get(*args: str) -> JSONObject:
    data: JSON = json.loads(kubectl("get", *args, "-o", "json"))
    if not isinstance(data, dict):
        raise Refused("Resposta inesperada da API Kubernetes.")
    return data


def patch_status(version: str, *, abort: bool = False) -> None:
    # Como no promote do Argo, só remove a pausa: controllerPause sinaliza a retomada.
    # O teste de resourceVersion e a mutação são atômicos; nunca repetir com nova versão.
    change = {"op": "remove", "path": "/status/pauseConditions"}
    if abort:
        change = {"op": "add", "path": "/status/abort", "value": True}
    payload = json.dumps([
        {"op": "test", "path": "/metadata/resourceVersion", "value": version}, change,
    ])
    _ = kubectl("patch", *ROLLOUT, "--subresource=status", "--type=json", "-p", payload)


@dataclass(frozen=True, slots=True)
class ProbePod:
    name: str
    uid: str
    container_id: str


def probe_pod(data: JSONObject, owner: ReplicaSet, *, require_ready: bool) -> ProbePod | None:
    if (field(data, "metadata", "labels", HASH_LABEL) != field(owner.template, "metadata", "labels", HASH_LABEL)
        or not controlled_by(data, "ReplicaSet", owner.uid)
        or field(data, "metadata", "deletionTimestamp") is not None
        or field(data, "status", "phase") != "Running"):
        return None
    conditions = field(data, "status", "conditions")
    if require_ready and (
        not isinstance(conditions, list) or not any(
            field(item, "type") == "Ready" and field(item, "status") == "True" for item in conditions
        )
    ):
        return None
    containers = field(data, "status", "containerStatuses")
    name, uid = text(data, "metadata", "name"), text(data, "metadata", "uid")
    if not re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,252}", name) or not uid or not isinstance(containers, list):
        return None
    for item in containers:
        if field(item, "name") == NAME and (not require_ready or field(item, "ready") is True):
            container_id = text(item, "containerID")
            if container_id:
                return ProbePod(name, uid, container_id)
    return None


@contextmanager
def port_forward(pod: ProbePod) -> Generator[str]:
    # O serviço pode trocar de seletor: encaminhar ao pod fixado evita testar outra revisão.
    command = [*KUBE, "port-forward", "--address=127.0.0.1", f"pod/{pod.name}", ":8080", "--pod-running-timeout=10s"]
    with subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as process:
        try:
            if process.stdout is None:
                raise Refused("Port-forward do preview sem saída.")
            with selectors.DefaultSelector() as selector:
                _ = selector.register(process.stdout, selectors.EVENT_READ)
                output = b""
                deadline = time.monotonic() + 20
                while time.monotonic() < deadline and selector.select(max(0, deadline - time.monotonic())):
                    chunk = os.read(process.stdout.fileno(), 4096)
                    if not chunk:
                        break
                    output += chunk
                    match = re.search(rb"^Forwarding from 127\.0\.0\.1:([0-9]+) -> 8080$", output, re.MULTILINE)
                    if match:
                        yield f"http://127.0.0.1:{int(match[1])}"
                        return
                    if len(output) > 8192:
                        break
            raise Refused("Port-forward do pod de preview indisponível.")
        finally:
            process.terminate()
            try:
                _ = process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()


class ProbeFailed(Refused):
    pass


def check_http(base: str) -> None:
    for endpoint in ("/health", "/ready"):
        result = subprocess.run(
            ["curl", "-q", "--silent", "--noproxy", "*", "--max-time", "5",
             "--output", "/dev/null", "--write-out", "%{http_code}", base + endpoint],
            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, timeout=8, check=False,
        )
        if result.returncode or not re.fullmatch(r"2[0-9]{2}", result.stdout):
            raise ProbeFailed(f"{endpoint} falhou no pod de preview (HTTP {result.stdout or '000'}).")


def read_rs(revision: Revision, revision_hash: str) -> ReplicaSet:
    return replica_set(get("rs", f"{NAME}-{revision_hash}"), revision_hash, revision.uid)


def precondition(before: Rollout, *, allow_unready: bool = False) -> Rollout:
    current = candidate(get(*ROLLOUT), allow_unready=allow_unready)
    if current is None or current.revision != before.revision:
        raise Refused("A revisão/pausa mudou durante os checks; nenhuma ação aplicada.")
    return current


def select_pod(revision: Revision, preview: ReplicaSet, *, allow_unready: bool) -> ProbePod:
    pods = field(get("pods", "-l", f"{HASH_LABEL}={revision.current}"), "items")
    if isinstance(pods, list):
        for require_ready in ((True, False) if allow_unready else (True,)):
            for item in pods:
                if isinstance(item, dict) and (pod := probe_pod(item, preview, require_ready=require_ready)) is not None:
                    return pod
    raise Refused("Nenhum pod apto pertence ao ReplicaSet que será testado.")


def smoke(rollout: Rollout, preview: ReplicaSet, *, reload: bool) -> ProbePod:
    revision = rollout.revision
    is_deploy_preview = not reload and revision.current != revision.stable
    pod = select_pod(revision, preview, allow_unready=is_deploy_preview)
    try:
        with port_forward(pod) as url:
            check_http(url)
    except ProbeFailed:
        if (is_deploy_preview
            and probe_pod(get("pod", pod.name), preview, require_ready=False) == pod
            and read_rs(revision, revision.current) == preview):
            current = precondition(rollout, allow_unready=not revision.pause)
            patch_status(current.version, abort=True)
        raise
    return pod


def verify_and_promote(rollout: Rollout, *, reload: bool) -> None:
    revision = rollout.revision
    preview = read_rs(revision, revision.current)
    stable = read_rs(revision, revision.stable) if reload else None
    if stable is not None:
        validate_reload(rollout, stable, preview)

    pod = smoke(rollout, preview, reload=reload)
    if revision.current != revision.stable and not revision.pause:
        raise Refused("Preview do deploy ainda não entrou em BlueGreenPause.")
    current = precondition(rollout)
    if (probe_pod(get("pod", pod.name), preview, require_ready=True) != pod
        or (stable is not None and read_rs(revision, revision.stable) != stable)
        or read_rs(revision, revision.current) != preview):
        raise Refused("O pod ou o ReplicaSet mudou durante os checks; nenhuma ação aplicada.")
    if not revision.pause:
        print(f"Revisão {revision.current} já ativa; /health e /ready OK.")
        return

    patch_status(current.version)
    deadline = time.monotonic() + 300
    while time.monotonic() < deadline:
        data = get(*ROLLOUT)
        if (text(data, "metadata", "uid") != revision.uid
            or text(data, "status", "currentPodHash") != revision.current):
            raise Refused("Outra revisão substituiu o preview após o pedido de promoção.")
        settled = candidate(data)
        if settled is not None and not settled.revision.pause:
            print(f"Revisão {revision.current} promovida; /health e /ready OK.")
            return
        time.sleep(3)
    raise Refused("A promoção não convergiu no hash esperado.")


def run(args: list[str]) -> None:
    match args:
        case ["reload"]:
            expected = os.environ.get("EXPECTED_PREVIEW_HASH", "")
            if not HASH.fullmatch(expected):
                raise Refused("expected_preview_hash inválido.")
            rollout = candidate(get(*ROLLOUT))
            if rollout is None or not rollout.revision.pause or rollout.revision.current != expected:
                raise Refused("O hash solicitado não está em BlueGreenPause na geração observada.")
            verify_and_promote(rollout, reload=True)
        case ["deploy"]:
            k8s_only = os.environ.get("DEPLOY_K8S_ONLY")
            digest = os.environ.get("DIGEST", "")
            if k8s_only not in ("true", "false") or (k8s_only == "false" and not DIGEST.fullmatch(digest)):
                raise Refused("Deploy sem modo ou digest esperado válido.")
            deadline = time.monotonic() + 600
            while True:
                timed_out = time.monotonic() >= deadline
                rollout = candidate(get(*ROLLOUT), allow_unready=timed_out)
                if rollout is not None and (k8s_only == "true" or any(
                    name == NAME and group == "containers" and image.endswith(f"@{digest}")
                    for group, name, image in images(rollout.template)
                )):
                    verify_and_promote(rollout, reload=False)
                    return
                if timed_out:
                    break
                time.sleep(5)
            raise Refused("O Rollout não observou a revisão esperada do deploy a tempo.")
        case _:
            raise Refused("Uso: python3 -m scripts.promote_staging deploy|reload")


if __name__ == "__main__":
    try:
        run(sys.argv[1:])
    except Refused as error:
        sys.exit(str(error))
    except (OSError, subprocess.TimeoutExpired, json.JSONDecodeError) as error:
        sys.exit(f"Falha de infraestrutura durante os checks ({type(error).__name__}).")

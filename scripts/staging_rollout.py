from copy import deepcopy
from dataclasses import dataclass
import json
import re
from typing import Final

JSON = dict[str, "JSON"] | list["JSON"] | str | int | float | bool | None
JSONObject = dict[str, JSON]

NAME: Final = "catalogo"
HASH_LABEL: Final = "rollouts-pod-template-hash"
RELOAD_ANNOTATION: Final = "reloader.stakater.com/last-reloaded-from"
HASH: Final = re.compile(r"[a-z0-9]{1,63}")
DIGEST: Final = re.compile(r"sha256:[0-9a-f]{64}")
PINNED_IMAGE: Final = re.compile(r"[^\s@]+@sha256:[0-9a-f]{64}")


class Refused(Exception):
    """Não é seguro prosseguir com esta revisão."""


def field(data: JSON, *path: str) -> JSON:
    for key in path:
        data = data.get(key) if isinstance(data, dict) else None
    return data


def text(data: JSON, *path: str) -> str:
    value = field(data, *path)
    return value if isinstance(value, str) else ""


def canonical(data: JSON) -> str:
    return json.dumps(data, sort_keys=True, separators=(",", ":"))


@dataclass(frozen=True, slots=True)
class Revision:
    uid: str
    generation: int
    current: str
    stable: str
    pause: str
    template: str


@dataclass(frozen=True, slots=True)
class Rollout:
    revision: Revision
    version: str
    template: JSONObject


def candidate(data: JSONObject, *, allow_unready: bool = False) -> Rollout | None:
    if (field(data, "spec", "strategy", "blueGreen", "autoPromotionEnabled") is not False
        or field(data, "spec", "strategy", "blueGreen", "activeService") != NAME
        or field(data, "spec", "strategy", "blueGreen", "previewService") != f"{NAME}-preview"
        or field(data, "spec", "workloadRef") is not None):
        raise Refused("Estratégia BlueGreen do Catálogo não reconhecida.")
    generation = field(data, "metadata", "generation")
    observed = field(data, "status", "observedGeneration")
    if type(generation) is not int or generation <= 0 or str(generation) != str(observed):
        return None
    if (field(data, "metadata", "deletionTimestamp") is not None
        or field(data, "spec", "paused") is True
        or field(data, "status", "abort") is True
        or field(data, "status", "promoteFull") is True):
        return None
    uid = text(data, "metadata", "uid")
    version = text(data, "metadata", "resourceVersion")
    template = field(data, "spec", "template")
    if not uid or not version or not isinstance(template, dict):
        raise Refused("Rollout sem identidade ou template.")

    current = text(data, "status", "currentPodHash")
    stable = text(data, "status", "stableRS")
    if not HASH.fullmatch(current) or not HASH.fullmatch(stable):
        return None
    if (field(data, "status", "blueGreen", "previewSelector") != current
        or field(data, "status", "blueGreen", "activeSelector") != stable):
        return None

    pauses = field(data, "status", "pauseConditions")
    pause = ""
    if current == stable:
        if pauses or field(data, "status", "phase") != "Healthy":
            return None
    elif pauses:
        if not isinstance(pauses, list) or len(pauses) != 1:
            return None
        pause = text(pauses[0], "startTime")
        if (not pause or field(pauses[0], "reason") != "BlueGreenPause"
            or field(data, "status", "controllerPause") is not True):
            return None
    elif not allow_unready or field(data, "status", "controllerPause") is True:
        return None
    return Rollout(Revision(uid, generation, current, stable, pause, canonical(template)), version, template)


def controlled_by(data: JSONObject, kind: str, uid: str) -> bool:
    owners = field(data, "metadata", "ownerReferences")
    return isinstance(owners, list) and any(
        field(owner, "controller") is True and field(owner, "kind") == kind and field(owner, "uid") == uid
        for owner in owners
    )


@dataclass(frozen=True, slots=True)
class ReplicaSet:
    uid: str
    template: JSONObject


def replica_set(data: JSONObject, revision_hash: str, rollout_uid: str) -> ReplicaSet:
    template = field(data, "spec", "template")
    uid = text(data, "metadata", "uid")
    if (not uid or not isinstance(template, dict) or not controlled_by(data, "Rollout", rollout_uid)
        or field(data, "metadata", "deletionTimestamp") is not None
        or field(data, "metadata", "labels", HASH_LABEL) != revision_hash
        or field(template, "metadata", "labels", HASH_LABEL) != revision_hash):
        raise Refused("ReplicaSet não corresponde à revisão do Rollout.")
    return ReplicaSet(uid, template)


def images(template: JSONObject) -> tuple[tuple[str, str, str], ...]:
    refs: list[tuple[str, str, str]] = []
    for group in ("containers", "initContainers", "ephemeralContainers"):
        containers = field(template, "spec", group)
        if containers is None and group != "containers":
            continue
        if not isinstance(containers, list) or (group == "containers" and not containers):
            raise Refused("Template sem lista válida de containers.")
        for container in containers:
            name, image = text(container, "name"), text(container, "image")
            if not name or not image:
                raise Refused("Template com container sem nome ou imagem.")
            refs.append((group, name, image))
    return tuple(refs)


def normalize(template: JSONObject) -> str:
    stripped = deepcopy(template)
    labels = field(stripped, "metadata", "labels")
    if isinstance(labels, dict) and HASH_LABEL in labels:
        del labels[HASH_LABEL]
    metadata = field(stripped, "metadata")
    annotations = field(metadata, "annotations")
    if isinstance(metadata, dict) and isinstance(annotations, dict):
        if RELOAD_ANNOTATION in annotations:
            del annotations[RELOAD_ANNOTATION]
            if not annotations:
                del metadata["annotations"]
    return canonical(stripped)


def validate_reload(rollout: Rollout, stable: ReplicaSet, preview: ReplicaSet) -> None:
    refs = images(preview.template)
    if (not all(PINNED_IMAGE.fullmatch(image) for _, _, image in refs)
        or refs != images(stable.template) or refs != images(rollout.template)):
        raise Refused("Recarga exige imagens idênticas fixadas por digest em todos os containers.")
    annotation = text(preview.template, "metadata", "annotations", RELOAD_ANNOTATION)
    if (not annotation.strip()
        or annotation == text(stable.template, "metadata", "annotations", RELOAD_ANNOTATION)
        or annotation != text(rollout.template, "metadata", "annotations", RELOAD_ANNOTATION)
        or normalize(preview.template) != normalize(stable.template)):
        raise Refused("O preview não é uma mudança exclusiva da anotação de recarga.")

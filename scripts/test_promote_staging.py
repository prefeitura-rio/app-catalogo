from collections.abc import Generator
from contextlib import contextmanager
from copy import deepcopy
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import threading
from types import SimpleNamespace
from typing import final
import unittest
from unittest.mock import patch

from scripts import promote_staging as promotion
from scripts.staging_rollout import HASH_LABEL, JSON, JSONObject, RELOAD_ANNOTATION, Refused, field

STABLE = "65b54b756d"
PREVIEW = "697c866cd9"
PINNED = "registry.example.test/catalogo@sha256:" + "a" * 64
ANNOTATION = '{"type":"CONFIGMAP","name":"fixture","hash":"non-sensitive"}'


def template(revision: str, annotation: str = "", image: str = PINNED) -> JSONObject:
    annotations: JSONObject = {"example.test/setting": "unchanged"}
    if annotation:
        annotations[RELOAD_ANNOTATION] = annotation
    labels: JSONObject = {"app": "catalogo"}
    if revision:
        labels[HASH_LABEL] = revision
    return {
        "metadata": {"labels": labels, "annotations": annotations},
        "spec": {
            "containers": [{"name": "catalogo", "image": image}],
            "initContainers": [{"name": "init", "image": PINNED}],
        },
    }


def owner(kind: str, uid: str) -> JSONObject:
    return {"kind": kind, "uid": uid, "controller": True}


def rs(revision: str, pod_template: JSONObject) -> JSONObject:
    return {
        "metadata": {"uid": revision, "labels": {HASH_LABEL: revision}, "ownerReferences": [owner("Rollout", "rollout-uid")]},
        "spec": {"template": pod_template},
    }


@final
class Scenario:
    def __init__(self) -> None:
        self.rollout: JSONObject = {
            "metadata": {"uid": "rollout-uid", "generation": 8, "resourceVersion": "42"},
            "spec": {
                "strategy": {"blueGreen": {"activeService": "catalogo", "previewService": "catalogo-preview", "autoPromotionEnabled": False}},
                "template": template("", ANNOTATION),
            },
            "status": {
                "observedGeneration": "8", "phase": "Paused", "currentPodHash": PREVIEW, "stableRS": STABLE,
                "blueGreen": {"activeSelector": STABLE, "previewSelector": PREVIEW}, "controllerPause": True,
                "pauseConditions": [{"reason": "BlueGreenPause", "startTime": "2026-12-08T10:00:00Z"}],
            },
        }
        self.stable = rs(STABLE, template(STABLE))
        self.preview = rs(PREVIEW, template(PREVIEW, ANNOTATION))
        self.pod: JSONObject = {
            "metadata": {"name": "preview-pod", "uid": "pod-uid", "labels": {HASH_LABEL: PREVIEW}, "ownerReferences": [owner("ReplicaSet", PREVIEW)]},
            "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}],
                       "containerStatuses": [{"name": "catalogo", "ready": True, "containerID": "containerd://preview"}]},
        }
        self.requests: list[str] = []
        self.patches: list[JSON] = []
        self.active = STABLE
        self.http_failure = ""
        self.http_status = 503
        self.replace_preview = False
        self.replace_replicaset = False
        self.stale_patch = False
        self.unavailable = False

    @staticmethod
    def mapping(data: JSONObject, *path: str) -> JSONObject:
        value = field(data, *path)
        assert isinstance(value, dict)
        return value

    def kubectl(self, *args: str) -> str:
        match args:
            case ("get", "rollout.argoproj.io", "catalogo", "-o", "json"):
                if self.unavailable:
                    raise Refused("API Kubernetes indisponível no cenário de teste.")
                return json.dumps(self.rollout)
            case ("get", "rs", name, "-o", "json") if name in (f"catalogo-{STABLE}", f"catalogo-{PREVIEW}"):
                return json.dumps(self.stable if name == f"catalogo-{STABLE}" else self.preview)
            case ("get", "pods", "-l", selector, "-o", "json") if selector == f"{HASH_LABEL}={PREVIEW}":
                impostor = deepcopy(self.pod)
                self.mapping(impostor, "metadata").update(name="impostor", ownerReferences=[owner("ReplicaSet", STABLE)])
                return json.dumps({"items": [impostor, self.pod]})
            case ("get", "pod", "preview-pod", "-o", "json"):
                return json.dumps(self.pod)
            case ("patch", "rollout.argoproj.io", "catalogo", "--subresource=status", "--type=json", "-p", payload):
                operations: JSON = json.loads(payload)
                self.patches.append(operations)
                meta = self.mapping(self.rollout, "metadata")
                if self.stale_patch:
                    meta.update(resourceVersion="44", generation=9)
                assert isinstance(operations, list) and len(operations) == 2
                assert operations[0] == {"op": "test", "path": "/metadata/resourceVersion", "value": "43"}
                if meta["resourceVersion"] != "43":
                    raise Refused("Precondição recusada pela API de teste.")
                status = self.mapping(self.rollout, "status")
                if operations[1] == {"op": "add", "path": "/status/abort", "value": True}:
                    status["abort"] = True
                else:
                    assert operations[1] == {"op": "remove", "path": "/status/pauseConditions"}
                    self.active = PREVIEW
                    status.update(stableRS=PREVIEW, phase="Healthy", controllerPause=False)
                    del status["pauseConditions"]
                    self.mapping(status, "blueGreen").update(activeSelector=PREVIEW)
                return ""
            case _:
                raise AssertionError(f"Comando inesperado: {args[:3]}")

    @contextmanager
    def forward(self, pod: promotion.ProbePod) -> Generator[str]:
        assert pod.name == "preview-pod"
        scenario = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                scenario.requests.append(self.path)
                self.send_response(scenario.http_status if self.path == scenario.http_failure else 200)
                self.end_headers()

            def log_message(self, format: str, *args: str) -> None:
                return

        with HTTPServer(("127.0.0.1", 0), Handler) as server:
            thread = threading.Thread(target=server.serve_forever)
            thread.start()
            try:
                yield f"http://127.0.0.1:{server.server_port}"
            finally:
                server.shutdown()
                thread.join()
                self.mapping(self.rollout, "metadata").update(resourceVersion="43")
                if self.replace_preview:
                    self.mapping(self.rollout, "status").update(currentPodHash="68b5f84766")
                if self.replace_replicaset:
                    self.mapping(self.preview, "metadata").update(uid="replacement-rs")

    def run(self, expected: str = PREVIEW, *, mode: str = "reload") -> None:
        env = {"EXPECTED_PREVIEW_HASH": expected, "DEPLOY_K8S_ONLY": "false", "DIGEST": "sha256:" + "a" * 64}
        with (patch.dict("os.environ", env),
              patch.object(promotion, "kubectl", self.kubectl),
              patch.object(promotion, "port_forward", self.forward)):
            promotion.run([mode])


class TestStagingReload(unittest.TestCase):
    def test_configmap_reload_promotes_only_after_both_checks(self) -> None:
        scenario = Scenario()
        scenario.run()
        self.assertEqual(scenario.requests, ["/health", "/ready"])
        self.assertEqual(scenario.active, PREVIEW)
        self.assertEqual(len(scenario.patches), 1)

    def test_missing_or_different_digest_on_any_image_never_writes(self) -> None:
        for group in ("containers", "initContainers"):
            for image in ("registry.example.test/catalogo:latest", PINNED[:-1] + "b"):
                with self.subTest(group=group, image=image):
                    scenario = Scenario()
                    for resource in (scenario.preview, scenario.rollout):
                        spec = scenario.mapping(resource, "spec", "template", "spec")
                        containers = spec[group]
                        assert isinstance(containers, list) and isinstance(containers[0], dict)
                        containers[0]["image"] = image
                    with self.assertRaises(Refused):
                        scenario.run()
                    self.assertEqual(scenario.patches, [])
                    self.assertEqual(scenario.requests, [])

    def test_annotation_must_change_and_no_other_declaration_can_change(self) -> None:
        for key, value in ((RELOAD_ANNOTATION, ""), ("example.test/setting", "changed")):
            with self.subTest(key=key):
                scenario = Scenario()
                for resource in (scenario.preview, scenario.rollout):
                    scenario.mapping(resource, "spec", "template", "metadata", "annotations")[key] = value
                with self.assertRaises(Refused):
                    scenario.run()
                self.assertEqual(scenario.patches, [])

    def test_invalid_input_different_revision_or_wrong_paused_generation_never_writes(self) -> None:
        for expected, generation in (("--invalid", "8"), (STABLE, "8"), (PREVIEW, "7")):
            with self.subTest(expected=expected, generation=generation):
                scenario = Scenario()
                scenario.mapping(scenario.rollout, "status")["observedGeneration"] = generation
                with self.assertRaises(Refused):
                    scenario.run(expected)
                self.assertEqual(scenario.patches, [])

    def test_foreign_replicaset_never_writes(self) -> None:
        scenario = Scenario()
        scenario.mapping(scenario.preview, "metadata")["ownerReferences"] = [owner("Rollout", "foreign")]
        with self.assertRaises(Refused):
            scenario.run()
        self.assertEqual(scenario.patches, [])

    def test_changed_preview_after_http_never_writes(self) -> None:
        scenario = Scenario()
        scenario.replace_preview = True
        with self.assertRaises(Refused):
            scenario.run()
        self.assertEqual(scenario.requests, ["/health", "/ready"])
        self.assertEqual(scenario.patches, [])

    def test_replicaset_recreated_during_smoke_never_writes_even_with_same_hash(self) -> None:
        scenario = Scenario()
        scenario.replace_replicaset = True
        with self.assertRaises(Refused):
            scenario.run()
        self.assertEqual(scenario.requests, ["/health", "/ready"])
        self.assertEqual(scenario.patches, [])

    def test_conflict_at_patch_keeps_stable_and_never_retries(self) -> None:
        scenario = Scenario()
        scenario.stale_patch = True
        with self.assertRaises(Refused):
            scenario.run()
        self.assertEqual(scenario.active, STABLE)
        self.assertEqual(len(scenario.patches), 1)

    def test_failed_health_or_readiness_never_promotes_or_aborts(self) -> None:
        for endpoint, http_status in (("/health", 503), ("/ready", 503), ("/ready", 302)):
            with self.subTest(endpoint=endpoint, http_status=http_status):
                scenario = Scenario()
                scenario.http_failure = endpoint
                scenario.http_status = http_status
                with self.assertRaises(promotion.ProbeFailed):
                    scenario.run()
                self.assertIn(endpoint, scenario.requests)
                self.assertEqual(scenario.patches, [])

    def test_already_promoted_reload_does_not_write_again(self) -> None:
        scenario = Scenario()
        scenario.run()
        with self.assertRaises(Refused):
            scenario.run()
        self.assertEqual(len(scenario.patches), 1)

    def test_unavailable_cluster_does_not_write(self) -> None:
        scenario = Scenario()
        scenario.unavailable = True
        with self.assertRaises(Refused):
            scenario.run()
        self.assertEqual(scenario.patches, [])

    def test_normal_deploy_shares_smoke_and_promotion_without_requiring_reload_annotation(self) -> None:
        scenario = Scenario()
        for resource, revision in ((scenario.rollout, ""), (scenario.preview, PREVIEW)):
            scenario.mapping(resource, "spec")["template"] = template(revision)
        scenario.run(mode="deploy")
        self.assertEqual(scenario.requests, ["/health", "/ready"])
        self.assertEqual(scenario.active, PREVIEW)

    def test_normal_deploy_aborts_only_its_original_failed_preview(self) -> None:
        for replaced in (False, True):
            with self.subTest(replaced=replaced):
                scenario = Scenario()
                scenario.http_failure = "/ready"
                scenario.replace_preview = replaced
                with self.assertRaises(Refused):
                    scenario.run(mode="deploy")
                self.assertEqual(scenario.active, STABLE)
                self.assertEqual(len(scenario.patches), 0 if replaced else 1)

    def test_normal_deploy_can_abort_owned_preview_that_never_entered_pause(self) -> None:
        scenario = Scenario()
        scenario.http_failure = "/ready"
        status = scenario.mapping(scenario.rollout, "status")
        del status["pauseConditions"]
        status.update(controllerPause=False, phase="Progressing")
        scenario.mapping(scenario.pod, "status").update(
            conditions=[{"type": "Ready", "status": "False"}],
            containerStatuses=[{"name": "catalogo", "ready": False, "containerID": "containerd://preview"}],
        )
        clock = iter((0.0, 601.0))
        with patch.object(promotion, "time", SimpleNamespace(monotonic=lambda: next(clock))):
            with self.assertRaises(promotion.ProbeFailed):
                scenario.run(mode="deploy")
        self.assertEqual(scenario.requests, ["/health", "/ready"])
        self.assertIs(status["abort"], True)
        self.assertEqual(scenario.active, STABLE)

    def test_paused_preview_loses_readiness_only_normal_deploy_can_abort(self) -> None:
        for mode in ("deploy", "reload"):
            with self.subTest(mode=mode):
                scenario = Scenario()
                scenario.http_failure = "/ready"
                scenario.mapping(scenario.pod, "status")["conditions"] = [{"type": "Ready", "status": "False"}]
                with self.assertRaises(Refused):
                    scenario.run(mode=mode)
                status = scenario.mapping(scenario.rollout, "status")
                self.assertIs(status.get("abort", False), mode == "deploy")
                self.assertEqual(scenario.active, STABLE)

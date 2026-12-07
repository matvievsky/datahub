from __future__ import annotations

import os
import uuid
from dataclasses import dataclass
from typing import Any

import pytest
import requests


@dataclass
class ApiClient:
    base_url: str

    def request(self, method: str, path: str, **kwargs: Any) -> requests.Response:
        timeout = kwargs.pop("timeout", 30)
        return requests.request(method, f"{self.base_url}{path}", timeout=timeout, **kwargs)

    def get(self, path: str, **kwargs: Any) -> requests.Response:
        return self.request("GET", path, **kwargs)

    def post(self, path: str, **kwargs: Any) -> requests.Response:
        return self.request("POST", path, **kwargs)


@pytest.fixture(scope="session")
def api() -> ApiClient:
    base_url = os.getenv("DATAHUB_BASE_URL", "http://127.0.0.1:8000").rstrip("/")
    client = ApiClient(base_url)
    try:
        response = client.get("/health", timeout=5)
    except requests.RequestException as exc:
        pytest.fail(
            f"Не удалось подключиться к DataHub по адресу {base_url}. "
            "Сначала запустите приложение и проверьте DATAHUB_BASE_URL. "
            f"Подробности: {exc}"
        )
    assert response.status_code == 200, (
        f"GET /health должен вернуть 200, получено {response.status_code}: {response.text[:500]}"
    )
    return client


@pytest.fixture
def workspace(api: ApiClient) -> dict[str, Any]:
    suffix = uuid.uuid4().hex[:12]
    dataset_response = api.post(
        "/datasets",
        json={
            "dataset_key": f"acceptance-{suffix}",
            "name": "DataHub acceptance dataset",
            "description": "Temporary dataset created by the supplied acceptance tests",
            "task_type": "classification",
        },
    )
    assert dataset_response.status_code == 201, (
        "POST /datasets должен вернуть 201. "
        f"Получено {dataset_response.status_code}: {dataset_response.text[:1000]}"
    )
    dataset = dataset_response.json()
    assert "id" in dataset, "Ответ POST /datasets должен содержать поле id"

    versions: dict[str, dict[str, Any]] = {}
    for version_key, version_number in (("v1", 1), ("v2", 2)):
        response = api.post(
            f"/datasets/{dataset['id']}/versions",
            json={
                "version_key": version_key,
                "version_number": version_number,
                "author": "acceptance-tests",
            },
        )
        assert response.status_code == 201, (
            "POST /datasets/{id}/versions должен вернуть 201. "
            f"Получено {response.status_code}: {response.text[:1000]}"
        )
        version = response.json()
        assert "id" in version, "Ответ создания версии должен содержать поле id"
        assert version.get("status", "draft") == "draft", "Новая версия должна создаваться в статусе draft"
        versions[version_key] = version

    return {"dataset": dataset, "versions": versions}

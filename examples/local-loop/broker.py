"""Fixed-scope host services for the local Kubernetes example."""
import json
import os
import re
import subprocess
import tempfile
from pathlib import Path

REPO_PATTERN = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")


def configured_repo():
    repo = os.getenv("EXAMPLE_GITHUB_REPO", "").strip()
    if not REPO_PATTERN.fullmatch(repo):
        raise RuntimeError("EXAMPLE_GITHUB_REPO must be set to a private owner/repo")
    return repo


def _backend():
    requested = os.getenv("BROKER_MODEL", "auto").strip().lower()
    if requested == "auto":
        requested = "deepseek" if os.getenv("DEEPSEEK_API_KEY") else "native"
    if requested not in ("deepseek", "native"):
        raise RuntimeError("BROKER_MODEL must be auto, deepseek, or native")
    return requested


def generate(spec, repo=None):
    repo = repo or configured_repo()
    result = subprocess.run(
        ["gh", "api", f"repos/{repo}",
         "--jq", "select(.private == true) | .full_name"],
        capture_output=True, text=True, check=True, timeout=30,
    )
    if result.stdout.strip() != repo:
        raise RuntimeError("GitHub private repository identity check failed")
    backend = _backend()
    with tempfile.TemporaryDirectory(prefix="factory-model-") as directory:
        root = Path(directory)
        dest = root / "result.json"
        schema = root / "schema.json"
        log_path = root / "model.log"
        schema.write_text(json.dumps({
            "type": "object", "properties": {"html": {"type": "string"}},
            "additionalProperties": False, "required": ["html"],
        }))
        prompt = ("Implement the technical document below as one self-contained HTML page "
                  "with inline JavaScript. All necessary input is below. Return the implementation "
                  "in the html field. Use accessible HTML. No external URLs or dependencies.\n\n" + spec)
        command = [
                "codex", "exec", "--no-read-memories", "--no-subagents",
                "--disable", "shell_tool", "--web-search", "disabled", "--ephemeral",
                "--sandbox", "read-only", "--skip-git-repo-check", "--effort", "low",
                "--output-schema", str(schema), "-o", str(dest), "-",
        ]
        env = os.environ.copy()
        cwd = root
        metadata = {"backend": backend, "private_repo": repo}
        if backend == "native":
            command.insert(2, "--ignore-user-config")
            metadata["provider"] = "signed-in-codex"
        else:
            if not env.get("DEEPSEEK_API_KEY"):
                raise RuntimeError("DEEPSEEK_API_KEY is required for the deepseek broker backend")
            model = os.getenv("DEEPSEEK_MODEL", "deepseek-flash")
            base_url = os.getenv("DEEPSEEK_BASE_URL", "https://api.deepseek.com")
            home = root / "codex-home"
            cwd = root / "work"
            home.mkdir()
            cwd.mkdir()
            (home / "config.toml").write_text(
                f'model = {json.dumps(model)}\n'
                'model_provider = "deepseek_broker"\n'
                'model_reasoning_effort = "low"\n'
                'model_reasoning_summary = "none"\n'
                'web_search = "disabled"\n'
                'approval_policy = "never"\n\n'
                '[model_providers.deepseek_broker]\n'
                'name = "DeepSeek"\n'
                f'base_url = {json.dumps(base_url)}\n'
                'env_key = "DEEPSEEK_API_KEY"\n'
                'wire_api = "responses"\n'
                'requires_openai_auth = false\n'
            )
            env["HOME"] = str(home)
            env["CODEX_HOME"] = str(home)
            metadata.update({"provider": "deepseek", "model": model})
        with log_path.open("w+") as log:
            run = subprocess.run(
                command, cwd=cwd, env=env, input=prompt, text=True,
                stdout=log, stderr=log, timeout=185,
            )
            if run.returncode:
                tail = log_path.read_text(errors="replace")[-2000:]
                raise RuntimeError(
                    f"Codex generation exited with status {run.returncode}: {tail}"
                )
        html = json.loads(dest.read_text())["html"]
        if not isinstance(html, str) or not 50 < len(html.encode()) <= 200000:
            raise ValueError("Model returned an invalid page size")
        return html, repo, metadata

import hashlib
import http.client
import socket
import ssl
from contextlib import redirect_stderr
import io
from unittest.mock import patch
import urllib.error
import subprocess
import os
import base64
import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
import urllib.request

MODULE = Path(__file__).resolve().parents[1] / "sync_gitee_release.py"
spec = importlib.util.spec_from_file_location("mirror", MODULE)
mirror = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mirror)
TAG = "v2.1.2"
COMMIT = "a" * 40


class FakeClient:
    def __init__(self):
        self.originals = {name: ("original:" + name).encode() for name in mirror.names(TAG)}
        self.sums = {name: hashlib.sha256(raw).hexdigest() for name, raw in self.originals.items()}
        self.originals["checksums.txt"] = "".join(f"{self.sums[name]}  {name}\n" for name in sorted(self.sums)).encode()
        self.github = {"tag_name": TAG, "draft": False, "prerelease": False,
            "assets": [{"name": n, "size": len(b), "digest": "sha256:" + hashlib.sha256(b).hexdigest()}
                       for n, b in self.originals.items()]}
        self.commit = COMMIT
        self.gitee_commit = COMMIT
        self.gitee = None
        self.remote = {}
        self.writes = []
        self.reads = []
        self.fail_upload = ""
        self.bad_readback = ""
        self.duplicate_names = False
        self.final_wrong = False

    def get_json(self, url, missing=False):
        self.reads.append(url)
        if "api.github.com" in url and "/releases/" in url:
            return self.github
        if "/git/ref/tags/" in url:
            return {"object": {"type": "commit", "sha": self.commit}}
        if "/tags?page=" in url:
            return [{"name": TAG, "commit": {"sha": self.gitee_commit}}]
        if "/attach_files?" in url:
            result = [{"name": name, "id": i + 1} for i, name in enumerate(self.remote)]
            return result + result[:1] if self.duplicate_names else result
        if "gitee.com/api/" in url and "/releases/tags/" in url:
            return self.gitee
        raise AssertionError("unexpected request " + url)

    def read(self, url, limit=mirror.MAX_JSON, **kwargs):
        self.reads.append(url)
        name = url.rsplit("/", 1)[-1]
        if "gitee.com" in url and name not in self.remote and kwargs.get("missing"):
            return None
        raw = self.originals[name] if "github.com" in url else self.remote[name]
        if "gitee.com" in url and name == self.bad_readback:
            return b"corrupted remote bytes"
        if len(raw) > limit:
            raise mirror.SyncError("oversized")
        return raw

    def authenticated_login(self, token):
        return "fixture-user"

    def upload_attachment(self, url, token, name, payload, *, retry=False):
        self.writes.append(("POST", url, {}, name))
        if name == self.fail_upload:
            raise mirror.UploadError("uncertain write")
        self.remote[name] = payload

    def form(self, url, fields, token, method="POST"):
        self.writes.append((method, url, fields.copy(), None))
        if method == "PATCH":
            self.gitee["prerelease"] = False
            result = self.gitee.copy()
            if self.final_wrong:
                result["target_commitish"] = "b" * 40
            return result
        self.gitee = {"id": 7, "tag_name": TAG, "target_commitish": COMMIT, "prerelease": True,
                      "name": fields["name"], "body": fields["body"]}
        return self.gitee

    def complete(self, published=True):
        self.gitee = {"id": 7, "tag_name": TAG, "target_commitish": COMMIT, "prerelease": not published,
                      "name": "Existing release title", "body": "Existing release description"}
        self.remote = self.originals.copy()
        self.remote[mirror.MARKER] = mirror.json_bytes({"schemaVersion": 1, "tag": TAG, "commit": COMMIT,
             "checksumsSha256": hashlib.sha256(self.originals["checksums.txt"]).hexdigest(), "assets": self.sums})


class SyncTests(unittest.TestCase):
    def run_sync(self, client, **kwargs):
        def verify_tag(*args, **kwargs):
            if client.gitee_commit != kwargs["commit"]:
                raise mirror.SyncError("Gitee tag commit differs")
        with (tempfile.TemporaryDirectory() as temp,
              patch.object(mirror, "ensure_gitee_tag", side_effect=verify_tag),
              patch.object(mirror.time, "sleep")):
            return mirror.synchronize(client, github_repo="official/pipewright", gitee_repo="mirror/pipewright",
                tag=TAG, directory=temp, token="fixture-token", **kwargs)

    def test_original_six_artifacts_marker_last_and_publish(self):
        client = FakeClient()
        result = self.run_sync(client, expected_commit=COMMIT)
        uploads = [w[3] for w in client.writes if w[3]]
        self.assertEqual(len(uploads), 8)
        self.assertEqual(uploads[-1], mirror.MARKER)
        self.assertEqual(client.writes[-1][0], "PATCH")
        self.assertFalse(client.gitee["prerelease"])
        self.assertEqual(result["archives"], 6)
        self.assertEqual(result["result"], "published")
        self.assertEqual(json.loads(client.remote[mirror.MARKER])["assets"], client.sums)

    def test_identical_published_release_is_read_only(self):
        client = FakeClient(); client.complete()
        self.assertEqual(self.run_sync(client)["result"], "already_identical")
        self.assertEqual(client.writes, [])

    def test_existing_marker_with_different_json_formatting_is_read_only(self):
        client = FakeClient()
        client.complete()
        marker = json.loads(client.remote[mirror.MARKER])
        client.remote[mirror.MARKER] = json.dumps(dict(reversed(list(marker.items()))), indent=2).encode()
        self.assertEqual(self.run_sync(client)["result"], "already_identical")
        self.assertEqual(client.writes, [])

    def test_existing_marker_with_changed_contents_or_duplicate_fields_is_rejected(self):
        for corrupt in (b'{"schemaVersion":1,"schemaVersion":1}',
                        b'{"schemaVersion":true}',
                        b'{"schemaVersion":1,"tag":"v2.0.0"}'):
            with self.subTest(corrupt=corrupt):
                client = FakeClient()
                client.complete()
                client.remote[mirror.MARKER] = corrupt
                with self.assertRaises(mirror.SyncError):
                    self.run_sync(client)
                self.assertEqual(client.writes, [])

    def test_partial_staging_resumes_only_missing(self):
        client = FakeClient(); client.complete(published=False)
        del client.remote[mirror.MARKER]
        missing = mirror.names(TAG)[-1]; del client.remote[missing]
        self.run_sync(client)
        self.assertEqual([w[3] for w in client.writes if w[3]], [missing, mirror.MARKER])
        self.assertEqual(client.writes[-1][2]["name"], "Existing release title")
        self.assertEqual(client.writes[-1][2]["body"], "Existing release description")

    def test_mismatching_existing_remote_never_overwritten(self):
        for published in (True, False):
            with self.subTest(published=published):
                client = FakeClient(); client.complete(published)
                client.remote[mirror.names(TAG)[0]] = b"other bytes"
                with self.assertRaises(mirror.SyncError): self.run_sync(client)
                self.assertEqual(client.writes, [])

    def test_published_incomplete_release_never_mutated(self):
        client = FakeClient(); client.complete(); del client.remote[mirror.MARKER]
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(client.writes, [])

    def test_source_prerelease_or_draft_rejected(self):
        for key in ("prerelease", "draft"):
            client = FakeClient(); client.github[key] = True
            with self.assertRaises(mirror.SyncError): self.run_sync(client)
            self.assertEqual(client.writes, [])

    def test_original_digest_and_size_required(self):
        for change in ("digest", "size"):
            client = FakeClient(); client.github["assets"][0][change] = "invalid"
            with self.assertRaises(mirror.SyncError): self.run_sync(client)
            self.assertEqual(client.writes, [])

    def test_original_checksums_must_match_all_six(self):
        client = FakeClient()
        client.originals[mirror.names(TAG)[0]] = b"altered archive"
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(client.writes, [])

    def test_checksum_duplicate_or_extra_rejected(self):
        client = FakeClient(); raw = client.originals["checksums.txt"]
        for bad in (raw + raw.splitlines()[0] + b"\n", raw + b"a" * 64 + b"  other.tar.gz\n"):
            with self.assertRaises(mirror.SyncError): mirror.checksum_entries(bad, mirror.names(TAG))

    def test_tag_commit_must_match_upstream_and_gitee(self):
        client = FakeClient()
        with self.assertRaises(mirror.SyncError): self.run_sync(client, expected_commit="b" * 40)
        self.assertEqual(client.writes, [])
        client.gitee_commit = "b" * 40
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(client.writes, [])

    def test_duplicate_attachment_listing_rejected(self):
        client = FakeClient(); client.complete(); client.duplicate_names = True
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(client.writes, [])

    def test_uncertain_upload_not_automatically_retried(self):
        client = FakeClient(); client.fail_upload = mirror.names(TAG)[0]
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(len([w for w in client.writes if w[3] == client.fail_upload]), 1)
        self.assertNotIn(mirror.MARKER, client.remote)
        self.assertFalse(any(w[0] == "PATCH" for w in client.writes))

    def test_confirmed_no_body_is_retried_once_after_checking_remote(self):
        class DisconnectedBeforeBody(FakeClient):
            def upload_attachment(self, url, token, name, payload, *, retry=False):
                if name == first and not retry:
                    self.writes.append(("POST", url, {}, name))
                    self.reads.clear()
                    raise mirror.UploadError("no body sent", retry_without_body=True)
                if name == first:
                    self.listed_before_retry = any("/attach_files?" in read for read in self.reads)
                return super().upload_attachment(url, token, name, payload, retry=retry)
        first = mirror.names(TAG)[0]
        client = DisconnectedBeforeBody()
        self.assertEqual(self.run_sync(client)["result"], "published")
        self.assertTrue(client.listed_before_retry)
        self.assertEqual(sum(w[3] == first for w in client.writes), 2)

    def test_retry_stops_after_second_no_body_failure(self):
        class Unreachable(FakeClient):
            def upload_attachment(self, url, token, name, payload, *, retry=False):
                self.writes.append(("POST", url, {}, name))
                raise mirror.UploadError("no body sent", retry_without_body=True)
        client = Unreachable()
        with self.assertRaisesRegex(mirror.SyncError, "release remains a prerelease"):
            self.run_sync(client)
        self.assertEqual([w[3] for w in client.writes if w[3]], [mirror.names(TAG)[0]] * 2)
        self.assertTrue(client.gitee["prerelease"])

    def test_no_retry_when_reconciliation_cannot_read_listing(self):
        class NoReadback(FakeClient):
            def upload_attachment(self, url, token, name, payload, *, retry=False):
                self.writes.append(("POST", url, {}, name))
                raise mirror.UploadError("no body sent", retry_without_body=True)

            def get_json(self, url, missing=False):
                if self.writes and self.writes[-1][3] is not None and "/attach_files?" in url:
                    raise mirror.ReadUnavailable("temporary read outage")
                return super().get_json(url, missing=missing)
        client = NoReadback()
        with self.assertRaisesRegex(mirror.SyncError, "readback is unavailable"):
            self.run_sync(client)
        self.assertEqual([w[3] for w in client.writes if w[3]], [mirror.names(TAG)[0]])
        self.assertTrue(client.gitee["prerelease"])

    def test_success_waits_for_public_attachment_download_visibility(self):
        class DelayedDownload(FakeClient):
            pending = 2

            def read(self, url, *args, **kwargs):
                if "gitee.com" in url and url.endswith(first) and self.pending:
                    self.pending -= 1
                    if self.pending:
                        raise mirror.ReadUnavailable("temporary read outage")
                    return None
                return super().read(url, *args, **kwargs)
        first = mirror.names(TAG)[0]
        client = DelayedDownload()
        self.assertEqual(self.run_sync(client)["result"], "published")
        self.assertEqual(client.pending, 0)
        self.assertEqual(sum(w[3] == first for w in client.writes), 1)

    def test_attachment_replaced_before_publication_stays_prerelease(self):
        class ChangedAfterVerification(FakeClient):
            def get_json(self, url, missing=False):
                items = super().get_json(url, missing=missing)
                if "/attach_files?" in url and mirror.MARKER in self.remote:
                    items[0]["id"] += 1000
                return items
        client = ChangedAfterVerification()
        with self.assertRaisesRegex(mirror.SyncError, "attachments changed"):
            self.run_sync(client)
        self.assertTrue(client.gitee["prerelease"])
        self.assertFalse(any(w[0] == "PATCH" for w in client.writes))

    def test_readback_failure_blocks_marker_and_publication(self):
        client = FakeClient(); client.bad_readback = mirror.names(TAG)[0]
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertNotIn(mirror.MARKER, client.remote)
        self.assertFalse(any(w[0] == "PATCH" for w in client.writes))

    def test_final_publication_identity_must_match(self):
        client = FakeClient(); client.final_wrong = True
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(len([w for w in client.writes if w[0] == "PATCH"]), 1)

    def test_repository_validation_preserves_legal_forks_only_exact_dot_segments_rejected(self):
        for repo in ("owner/.pipewright", "owner/-pipewright", "owner/pipewright..mirror", ".owner/pipewright"):
            self.assertTrue(mirror.valid_repository(repo), repo)
        for repo in ("./pipewright", "../pipewright", "owner/.", "owner/..", "owner//repo", "https://gitee.com/owner/repo"):
            self.assertFalse(mirror.valid_repository(repo), repo)

    def test_platform_archive_names_match_optional_v_contract(self):
        self.assertEqual(mirror.names("2.1.2"), mirror.names("v2.1.2"))

    def test_bad_repo_and_tag_rejected_before_network(self):
        client = FakeClient()
        for value in ("../bad", "v1.2.3-rc.1", "v1.2.3?token=x"):
            with tempfile.TemporaryDirectory() as temp, self.assertRaises(mirror.SyncError):
                mirror.synchronize(client, github_repo="official/pipewright", gitee_repo="mirror/pipewright",
                    tag=value, directory=temp, token="fixture-token")
        self.assertEqual(client.reads, [])

    def test_redirect_boundaries(self):
        handler = mirror.Redirects()
        for url in ("http://foruda.gitee.com/file", "https://evil.test/file", "https://u:p@foruda.gitee.com/file"):
            with self.assertRaises(mirror.SyncError):
                handler.redirect_request(urllib.request.Request("https://gitee.com/file"), None, 302, "", {}, url)
        with self.assertRaises(mirror.SyncError):
            handler.redirect_request(urllib.request.Request("https://gitee.com/api/v5/upload", data=b"secret", method="POST"),
                None, 307, "", {}, "https://foruda.gitee.com/file")

    def test_form_keeps_token_in_body(self):
        class Reply(io.BytesIO):
            status = 201
        class Opener:
            calls = []
            def open(self, request, timeout):
                self.calls.append(request)
                return Reply(b'{"id":7}')
        opener = Opener()
        with patch("urllib.request.build_opener", return_value=opener):
            client = mirror.Client()
            client.form("https://gitee.com/api/v5/repos/official/pipewright/releases", {"name": "fixture"}, "fixture-secret")
        self.assertEqual(len(opener.calls), 1)
        for req in opener.calls:
            self.assertNotIn("fixture-secret", req.full_url)
            self.assertIn(b"fixture-secret", req.data)
            self.assertEqual(req.get_method(), "POST")

    def test_gitee_profile_uses_bearer_header_without_url_token(self):
        class Reply(io.BytesIO): status = 200
        class Opener:
            calls = []
            def open(self, request, timeout):
                self.calls.append(request)
                return Reply(b'{"login":"fixture-user"}')
        opener = Opener()
        with patch("urllib.request.build_opener", return_value=opener):
            self.assertEqual(mirror.Client().authenticated_login("fixture-sensitive-token"), "fixture-user")
        self.assertEqual(opener.calls[0].full_url, "https://gitee.com/api/v5/user")
        self.assertEqual(opener.calls[0].get_header("Authorization"), "Bearer fixture-sensitive-token")
        self.assertIsNone(opener.calls[0].data)

    def test_transport_errors_do_not_print_signed_query_or_remote_body(self):
        class Opener:
            def open(self, request, timeout):
                raise urllib.error.URLError("https://foruda.gitee.com/file?token=fixture-sensitive")
        with patch("urllib.request.build_opener", return_value=Opener()):
            client = mirror.Client()
            with self.assertRaises(mirror.SyncError) as raised:
                client.read("https://gitee.com/official/pipewright/releases/download/v2.1.2/checksums.txt")
            self.assertNotIn("fixture-sensitive", str(raised.exception))
            self.assertIn("read failed", str(raised.exception))
            self.assertNotIn("uncertain", str(raised.exception))

    def test_json_duplicate_properties_rejected(self):
        with self.assertRaises(mirror.SyncError): mirror.parse_json(b'{"schemaVersion":1,"schemaVersion":2}')


    def test_accepted_upload_lost_response_continues_in_same_run_without_duplicate(self):
        class AcceptedThenDisconnected(FakeClient):
            disconnect = True
            def upload_attachment(self, url, token, name, payload, *, retry=False):
                super().upload_attachment(url, token, name, payload, retry=retry)
                if self.disconnect:
                    self.disconnect = False
                    raise mirror.UploadError("write outcome uncertain")
        client = AcceptedThenDisconnected()
        result = self.run_sync(client)
        self.assertEqual(result["result"], "published")
        self.assertEqual([w[3] for w in client.writes if w[3]],
                         mirror.names(TAG) + ["checksums.txt", mirror.MARKER])
        client.writes.clear()
        self.assertEqual(self.run_sync(client)["result"], "already_identical")
        self.assertEqual(client.writes, [])

    def test_accepted_but_different_upload_is_not_replaced(self):
        class AcceptedDifferent(FakeClient):
            def upload_attachment(self, url, token, name, payload, *, retry=False):
                super().upload_attachment(url, token, name, payload, retry=retry)
                self.remote[name] = b"different accepted bytes"
                raise mirror.UploadError("write outcome uncertain")
        client = AcceptedDifferent()
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        client.writes.clear()
        with self.assertRaises(mirror.SyncError): self.run_sync(client)
        self.assertEqual(client.writes, [])

    def test_accepted_final_patch_lost_response_is_reconciled_without_second_patch(self):
        class PublishedThenDisconnected(FakeClient):
            def form(self, url, fields, token, method="POST"):
                result = super().form(url, fields, token, method)
                if method == "PATCH":
                    raise mirror.SyncError("write outcome uncertain")
                return result
        client = PublishedThenDisconnected()
        self.assertEqual(self.run_sync(client)["result"], "published")
        self.assertFalse(client.gitee["prerelease"])
        self.assertIn(mirror.MARKER, client.remote)
        self.assertEqual(sum(w[0] == "PATCH" for w in client.writes), 1)
        client.writes.clear()
        self.assertEqual(self.run_sync(client)["result"], "already_identical")
        self.assertEqual(client.writes, [])


class FakeGit:
    def __init__(self, existing=None, fetched=COMMIT, pushed=COMMIT, fail_push=False):
        self.existing = existing
        self.fetched = fetched
        self.pushed = pushed
        self.fail_push = fail_push
        self.calls = []
        self.did_push = False

    def run(self, args, *, cwd, token="", username="", allowed=(0,)):
        self.calls.append((args, token))
        if args[0] == "ls-remote":
            commit = self.pushed if self.did_push else self.existing
            if commit is None:
                return subprocess.CompletedProcess(args, 2, stdout=b"", stderr=b"")
            ref = "refs/tags/" + TAG
            return subprocess.CompletedProcess(args, 0, stdout=("b" * 40 + "\t" + ref + "\n" + commit + "\t" + ref + "^{}\n").encode(), stderr=b"")
        if "rev-parse" in args:
            return subprocess.CompletedProcess(args, 0, stdout=(self.fetched + "\n").encode(), stderr=b"")
        if "push" in args:
            if self.fail_push:
                raise mirror.SyncError("uncertain push")
            self.did_push = True
        return subprocess.CompletedProcess(args, 0, stdout=b"", stderr=b"")


class GitTagTests(unittest.TestCase):
    def ensure(self, git):
        return mirror.ensure_gitee_tag(git, github_repo="official/pipewright", gitee_repo="mirror/pipewright",
                                      tag=TAG, commit=COMMIT, token="fixture-sensitive-token", username_lookup=lambda _: "fixture-user")

    def test_existing_peeled_commit_is_read_only(self):
        git = FakeGit(existing=COMMIT)
        self.assertEqual(self.ensure(git), "already_present")
        self.assertEqual(len(git.calls), 1)
        self.assertEqual(git.calls[0][1], "")

    def test_existing_different_tag_is_never_replaced(self):
        git = FakeGit(existing="c" * 40)
        with self.assertRaises(mirror.SyncError): self.ensure(git)
        self.assertEqual(len(git.calls), 1)

    def test_only_selected_exact_tag_is_fetched_and_pushed(self):
        git = FakeGit()
        self.assertEqual(self.ensure(git), "pushed")
        pushes = [(args, token) for args, token in git.calls if "push" in args]
        self.assertEqual(len(pushes), 1)
        args, token = pushes[0]
        self.assertEqual(args[-1], "refs/tags/" + TAG + ":refs/tags/" + TAG)
        self.assertNotIn("--force", args); self.assertNotIn("--mirror", args); self.assertNotIn("--tags", args)
        self.assertFalse(any("refs/heads/" in arg for arg in args))
        self.assertEqual(token, "fixture-sensitive-token")
        self.assertTrue(all(not auth for call, auth in git.calls if "push" not in call))
        fetched = [call for call, _ in git.calls if "fetch" in call][0]
        self.assertEqual(fetched[-1], args[-1])
        self.assertNotIn("--depth", fetched)

    def test_moved_github_tag_blocks_push(self):
        git = FakeGit(fetched="c" * 40)
        with self.assertRaises(mirror.SyncError): self.ensure(git)
        self.assertFalse(any("push" in call for call, _ in git.calls))

    def test_uncertain_push_is_not_retried(self):
        git = FakeGit(fail_push=True)
        with self.assertRaises(mirror.SyncError): self.ensure(git)
        self.assertEqual(len([call for call, _ in git.calls if "push" in call]), 1)

    def test_push_requires_final_remote_identity(self):
        git = FakeGit(pushed="c" * 40)
        with self.assertRaises(mirror.SyncError): self.ensure(git)
        self.assertEqual(len([call for call, _ in git.calls if "push" in call]), 1)

    def test_existing_tag_needs_no_authenticated_profile_lookup(self):
        git = FakeGit(existing=COMMIT)
        def forbidden(_): raise AssertionError("existing matching tag must stay read only")
        result = mirror.ensure_gitee_tag(git, github_repo="official/pipewright", gitee_repo="mirror/pipewright",
            tag=TAG, commit=COMMIT, token="", username_lookup=forbidden)
        self.assertEqual(result, "already_present")

    def test_missing_tag_requires_verified_account_login_before_fetch(self):
        git = FakeGit()
        with self.assertRaises(mirror.SyncError):
            mirror.ensure_gitee_tag(git, github_repo="official/pipewright", gitee_repo="mirror/pipewright",
                tag=TAG, commit=COMMIT, token="fixture-sensitive-token", username_lookup=lambda _: "invalid:user")
        self.assertEqual(len(git.calls), 1)

    def test_token_only_in_scoped_memory_header_and_traces_helpers_disabled(self):
        seen = []
        def runner(args, **kwargs):
            seen.append((args, kwargs))
            return subprocess.CompletedProcess(args, 0, stdout=b"ok", stderr=b"")
        with patch.dict(os.environ, {"GIT_TRACE_CURL": "1", "GIT_CONFIG_PARAMETERS": "bad", "GITEE_RELEASE_TOKEN": "fixture-sensitive-token", "GH_TOKEN": "other-fixture-token"}):
            git = mirror.GitCommand(runner)
            git.run(["push", "https://gitee.com/mirror/pipewright.git", "refs/tags/" + TAG + ":refs/tags/" + TAG], cwd=Path.cwd(), token="fixture-sensitive-token", username="fixture-user")
            git.run(["fetch", "https://github.com/official/pipewright.git", "refs/tags/" + TAG], cwd=Path.cwd())
        args, kwargs = seen[0]; env = kwargs["env"]
        self.assertNotIn("fixture-sensitive-token", " ".join(args))
        self.assertNotIn("GIT_TRACE_CURL", env); self.assertNotIn("GIT_CONFIG_PARAMETERS", env)
        self.assertNotIn("GITEE_RELEASE_TOKEN", env); self.assertNotIn("GH_TOKEN", env)
        config = {env[f"GIT_CONFIG_KEY_{i}"]: env[f"GIT_CONFIG_VALUE_{i}"] for i in range(int(env["GIT_CONFIG_COUNT"]))}
        self.assertEqual(config["credential.helper"], "")
        self.assertEqual(config["http.followRedirects"], "false")
        self.assertEqual(config["http.sslVerify"], "true")
        self.assertEqual(env["GIT_TERMINAL_PROMPT"], "0")
        self.assertEqual(env["GIT_CEILING_DIRECTORIES"], str(Path.cwd().resolve()))
        self.assertEqual(config["http.https://gitee.com/.extraHeader"], "Authorization: Basic " + base64.b64encode(b"fixture-user:fixture-sensitive-token").decode())
        self.assertFalse(kwargs["shell"])
        fetch_env = seen[1][1]["env"]
        self.assertFalse(any("Authorization" in val for key, val in fetch_env.items() if key.startswith("GIT_CONFIG_VALUE_")))

    def test_git_errors_never_echo_secret_or_automatically_retry(self):
        calls = []
        def runner(args, **kwargs):
            calls.append(args)
            return subprocess.CompletedProcess(args, 128, stdout=b"", stderr=b"fixture-sensitive-token remote detail")
        with self.assertRaises(mirror.SyncError) as raised:
            mirror.GitCommand(runner).run(["push", "https://gitee.com/mirror/pipewright.git"], cwd=Path.cwd(), token="fixture-sensitive-token", username="fixture-user")
        self.assertNotIn("fixture-sensitive-token", str(raised.exception))
        self.assertEqual(len(calls), 1)

    def test_invalid_tag_identity_fails_before_subprocess(self):
        git = FakeGit()
        with self.assertRaises(mirror.SyncError):
            mirror.ensure_gitee_tag(git, github_repo="official/pipewright", gitee_repo="../bad", tag=TAG, commit=COMMIT, token="fixture-sensitive-token")
        self.assertEqual(git.calls, [])


class TransportDiagnosticsTests(unittest.TestCase):
    def test_timeout_selection_and_fixed_success_diagnostics(self):
        cases = [
            ("https://api.github.com/repos/a/b/releases/tags/v2.2.0", "GET", 30, "github_release_api"),
            ("https://api.github.com/repos/a/b/git/ref/tags/v2.2.0", "GET", 30, "github_git_api"),
            ("https://gitee.com/api/v5/user", "GET", 30, "gitee_identity_api"),
            ("https://gitee.com/api/v5/repos/a/b/releases/1", "POST", 30, "gitee_release_api"),
            ("https://gitee.com/api/v5/repos/a/b/releases/1", "PATCH", 30, "gitee_release_api"),
            ("https://gitee.com/api/v5/repos/a/b/releases/1/attach_files", "GET", 30, "gitee_attachment_api"),
            ("https://github.com/a/b/releases/download/v2.2.0/archive.tar.gz", "GET", 180, "github_artifact"),
            ("https://gitee.com/a/b/releases/download/v2.2.0/archive.tar.gz", "GET", 180, "gitee_artifact"),
        ]
        class Reply(io.BytesIO): status = 200
        for url, method, expected_timeout, endpoint in cases:
            with self.subTest(method=method, endpoint=endpoint):
                calls = []
                class Opener:
                    def open(self, request, timeout):
                        calls.append(timeout)
                        return Reply(b"payload")
                stderr = io.StringIO()
                with patch("urllib.request.build_opener", return_value=Opener()), redirect_stderr(stderr):
                    self.assertEqual(mirror.Client().read(url + "?secret=fixture-sensitive", method=method,
                                                         data=b"fixture-sensitive" if method != "GET" else None), b"payload")
                self.assertEqual(calls, [expected_timeout])
                events = [json.loads(line) for line in stderr.getvalue().splitlines()]
                self.assertEqual([x["phase"] for x in events], ["open", "read_response"])
                self.assertEqual([x["event"] for x in events], ["request_started", "request_completed"])
                self.assertTrue(all(x["endpoint"] == endpoint and x["method"] == method for x in events))
                self.assertTrue(all(isinstance(x["elapsed_ms"], int) and x["elapsed_ms"] >= 0 for x in events))
                self.assertNotIn("fixture-sensitive", stderr.getvalue())
                self.assertNotIn("https://", stderr.getvalue())

    def test_open_and_response_errors_are_classified_sanitized_and_single_attempt(self):
        cases = [(TimeoutError("fixture-sensitive"), "timeout"),
                 (urllib.error.URLError(TimeoutError("fixture-sensitive")), "timeout"),
                 (urllib.error.URLError(ssl.SSLError("fixture-sensitive")), "tls"),
                 (urllib.error.URLError(socket.gaierror("fixture-sensitive")), "dns"),
                 (urllib.error.URLError("https://bad.test/?secret=fixture-sensitive"), "network"),
                 (http.client.IncompleteRead(b"fixture-sensitive"), "protocol")]
        for exc, kind in cases:
            for phase in ("open", "read_response"):
                for method in ("GET", "POST", "PATCH"):
                    with self.subTest(kind=kind, phase=phase, method=method):
                        calls = []
                        class Reply(io.BytesIO):
                            status = 200
                            def read(self, limit): raise exc
                        class Opener:
                            def open(self, request, timeout):
                                calls.append(timeout)
                                if phase == "open": raise exc
                                return Reply(b"")
                        stderr = io.StringIO()
                        with patch("urllib.request.build_opener", return_value=Opener()), redirect_stderr(stderr):
                            with self.assertRaises(mirror.SyncError) as raised:
                                mirror.Client().read("https://gitee.com/api/v5/repos/a/b/releases/1", method=method)
                        self.assertEqual(len(calls), 1)
                        message = str(raised.exception)
                        self.assertNotIn("fixture-sensitive", stderr.getvalue() + message)
                        self.assertNotIn("https://", stderr.getvalue() + message)
                        event = json.loads(stderr.getvalue().splitlines()[-1])
                        self.assertEqual(event["phase"], phase)
                        self.assertEqual(event["error"], kind)
                        self.assertEqual(event["outcome"], "read_failed" if method == "GET" else "uncertain")
                        self.assertEqual("uncertain" in message, method != "GET")

    def test_http_errors_are_closed_and_writes_remain_uncertain(self):
        for method in ("GET", "POST", "PATCH"):
            body = io.BytesIO(b"fixture-sensitive response")
            error = urllib.error.HTTPError("https://gitee.com/?token=fixture-sensitive", 503,
                                          "fixture-sensitive", {}, body)
            class Opener:
                calls = 0
                def open(self, request, timeout):
                    self.calls += 1
                    raise error
            opener = Opener(); stderr = io.StringIO()
            with patch("urllib.request.build_opener", return_value=opener), redirect_stderr(stderr):
                with self.assertRaises(mirror.SyncError) as raised:
                    mirror.Client().read("https://gitee.com/api/v5/repos/a/b/releases/1", method=method)
            self.assertTrue(body.closed)
            self.assertEqual(opener.calls, 1)
            self.assertNotIn("fixture-sensitive", stderr.getvalue() + str(raised.exception))
            event = json.loads(stderr.getvalue().splitlines()[-1])
            self.assertEqual(event["http_status"], 503)
            self.assertEqual(event["outcome"], "read_failed" if method == "GET" else "uncertain")

    def test_missing_is_only_success_for_get_and_response_is_closed(self):
        for method in ("GET", "POST"):
            body = io.BytesIO(b"fixture-sensitive")
            class Opener:
                def open(self, request, timeout):
                    raise urllib.error.HTTPError(request.full_url, 404, "secret", {}, body)
            stderr = io.StringIO()
            with patch("urllib.request.build_opener", return_value=Opener()), redirect_stderr(stderr):
                if method == "GET":
                    self.assertIsNone(mirror.Client().read("https://gitee.com/api/v5/repos/a/b/releases/1", missing=True))
                else:
                    with self.assertRaises(mirror.SyncError):
                        mirror.Client().read("https://gitee.com/api/v5/repos/a/b/releases/1", method=method, missing=True)
            self.assertTrue(body.closed)
            event = json.loads(stderr.getvalue().splitlines()[-1])
            self.assertEqual(event["event"], "request_missing" if method == "GET" else "request_failed")

    def test_response_validation_failure_is_sanitized(self):
        class Opener:
            def open(self, request, timeout):
                raise mirror.SyncError("fixture-sensitive query or remote content")
        stderr = io.StringIO()
        with patch("urllib.request.build_opener", return_value=Opener()), redirect_stderr(stderr):
            with self.assertRaises(mirror.SyncError) as raised:
                mirror.Client().read("https://gitee.com/api/v5/repos/a/b/releases/1", method="POST")
        self.assertNotIn("fixture-sensitive", stderr.getvalue() + str(raised.exception))
        self.assertIn("uncertain", str(raised.exception))
        self.assertEqual(json.loads(stderr.getvalue().splitlines()[-1])["error"], "validation")


class AttachmentTransportTests(unittest.TestCase):
    url = "https://gitee.com/api/v5/repos/mirror/pipewright/releases/7/attach_files"

    def test_curl_puts_multipart_secret_only_in_stdin_and_uses_a_bounded_budget(self):
        response = subprocess.CompletedProcess([], 0, b"201 740\n", b"fixture-sensitive remote detail")
        stderr = io.StringIO()
        with (patch.object(subprocess, "run", return_value=response) as run,
              patch.dict(os.environ, {"GITEE_RELEASE_TOKEN": "fixture-sensitive", "SSLKEYLOGFILE": "ignored"}),
              redirect_stderr(stderr)):
            mirror.Client().upload_attachment(self.url, "fixture-sensitive", "checksums.txt", b"original", retry=True)
        args, kwargs = run.call_args
        command = args[0]
        self.assertEqual(command[:2], ["curl", "--disable"])
        self.assertEqual(command[-2:], ["--url", self.url])
        self.assertEqual(command[command.index("--max-time") + 1], str(mirror.UPLOAD_TIMEOUT_SECONDS))
        self.assertIn("--http1.1", command)
        self.assertNotIn("--location", command)
        self.assertNotIn("--retry", command)
        self.assertNotIn("fixture-sensitive", " ".join(command))
        self.assertNotIn("fixture-sensitive", stderr.getvalue())
        self.assertNotIn("GITEE_RELEASE_TOKEN", kwargs["env"])
        self.assertNotIn("SSLKEYLOGFILE", kwargs["env"])
        self.assertFalse(kwargs["shell"])
        self.assertIn(b'filename="checksums.txt"\r\n', kwargs["input"])
        self.assertIn(b"\r\n\r\nfixture-sensitive\r\n", kwargs["input"])
        self.assertIn(b"\r\n\r\noriginal\r\n", kwargs["input"])

    def test_only_zero_body_transient_uploads_are_retryable(self):
        for exit_code, metrics, retryable in (
            (7, b"000 0\n", True),
            (28, b"000 0\n", True),
            (0, b"503 0\n", True),
            (28, b"000 1\n", False),
            (52, b"100 24000000\n", False),
            (0, b"504 1000\n", False),
            (60, b"000 0\n", False),
            (28, b"", False),
        ):
            with self.subTest(exit_code=exit_code, metrics=metrics):
                response = subprocess.CompletedProcess([], exit_code, metrics, b"fixture-sensitive")
                stderr = io.StringIO()
                with patch.object(subprocess, "run", return_value=response), redirect_stderr(stderr):
                    with self.assertRaises(mirror.UploadError) as raised:
                        mirror.Client().upload_attachment(self.url, "fixture-sensitive", "checksums.txt", b"original")
                self.assertEqual(raised.exception.retry_without_body, retryable)
                self.assertNotIn("fixture-sensitive", str(raised.exception) + stderr.getvalue())

    def test_definitive_rejections_are_reported_without_retry(self):
        for status in (302, 401, 403, 413, 422, 507):
            with self.subTest(status=status):
                response = subprocess.CompletedProcess([], 0, f"{status} 0\n".encode(), b"fixture-sensitive")
                with patch.object(subprocess, "run", return_value=response), redirect_stderr(io.StringIO()):
                    with self.assertRaises(mirror.SyncError) as raised:
                        mirror.Client().upload_attachment(self.url, "fixture-sensitive", "checksums.txt", b"original")
                self.assertNotIsInstance(raised.exception, mirror.UploadError)
                self.assertIn(f"HTTP {status}", str(raised.exception))

    def test_curl_timeout_without_metrics_has_an_uncertain_outcome(self):
        with (patch.object(subprocess, "run", side_effect=subprocess.TimeoutExpired(["curl"], 310)),
              redirect_stderr(io.StringIO())):
            with self.assertRaises(mirror.UploadError) as raised:
                mirror.Client().upload_attachment(self.url, "fixture-sensitive", "checksums.txt", b"original")
        self.assertFalse(raised.exception.retry_without_body)

    def test_upload_only_targets_the_exact_gitee_api_endpoint(self):
        with patch.object(subprocess, "run") as run:
            for url in (self.url + "?token=x", self.url.replace("gitee.com", "example.com"), self.url.replace("mirror", "..")):
                with self.assertRaises(mirror.SyncError):
                    mirror.Client().upload_attachment(url, "fixture-sensitive", "checksums.txt", b"original")
        run.assert_not_called()


if __name__ == "__main__": unittest.main()

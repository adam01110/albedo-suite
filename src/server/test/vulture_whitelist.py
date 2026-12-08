"""Vulture whitelist for framework-invoked, wire-schema, and model-facing symbols.

Vulture scans production code in `python/` statically without running the model,
daemon, or test suites. Every entry here references the real symbol so `ty check`
flags stale entries if a symbol is renamed or deleted.
"""

import pickle
import reprlib
from typing import Any

from pydantic import BaseModel

import albedo_api
import albedo_cells
import albedo_hook_command
import albedo_lsp
import albedo_nix
import albedo_protocol
import albedo_spare
import albedo_spill
from albedo_plugins import (
    agents,
    artifacts,
    checklist,
    colab,
    commands,
    cua,
    cua_spaces,
    discord,
    files,
    imagegen,
    lcm,
    mail,
    mcp,
    memory,
    paperclips,
    photon,
    questions,
    remote,
    run,
    skills,
    transcript,
    webhooks,
    work,
    worktrees,
)
from albedo_plugins.browser import observation, page, session
from photon import wire as photon_wire


def _framework_and_api_symbols(
    *,
    repr_obj: reprlib.Repr,
    pickler: pickle.Pickler,
    unpickler: pickle.Unpickler,
    python_api: albedo_api.PythonApi,
    attach_media: albedo_api.AttachMedia,
    agent: agents.Agent,
    artifact: artifacts.Artifact,
    browser_page: page.Page,
    colab_status: colab.ColabStatus,
    mail_receipt: mail.Receipt,
    paperclip_vent: paperclips.Vent,
    photon_rpc_error: photon_wire.RpcError,
    answer_record: questions.AnswerRecord,
    question_set: questions.QuestionSet,
    skill_resources: skills.SkillResources,
    skill_page: skills.SkillPage,
    webhook: webhooks.Hook,
    darwin_watcher: Any,
) -> tuple[object, ...]:
    """Reference live symbols invisible to static production-only analysis."""
    return (
        # Python data model, stdlib hooks, and Pydantic configuration
        object.__doc__,
        BaseModel.model_config,
        repr_obj.maxother,
        repr_obj.maxstring,
        repr_obj.maxdict,
        repr_obj.maxlist,
        repr_obj.maxtuple,
        pickler.persistent_id,
        unpickler.persistent_load,
        # asyncio.ThreadedChildWatcher._do_waitpid override on older Darwin Pythons
        darwin_watcher._do_waitpid,
        # Protocol call signature and compatibility aliases on PythonApi
        attach_media.__call__,
        python_api.attach_image,
        # Types referenced by stringified typing.cast("...", ...) calls (TC006)
        albedo_api.PythonPlugin,
        albedo_spare._AdoptionIdentity,
        albedo_spill._SpillCodec,
        # Protobuf field-type constants exercised by cua_spaces tests
        cua_spaces.UINT64,
        cua_spaces.UINT32,
        # Model-facing kernel bindings (enforced by e2e/api_docs_test.py)
        albedo_cells.Output.read_shell,
        albedo_cells.Cells.last_id,
        # Model-facing plugin APIs and handles
        agents.Agent.siblings,
        agents.Agent.switch,
        agents.Agent.set_verifier,
        agents.Agent.search_messages,
        agents.Agent.delete,
        agents.Agents.cancel_all,
        agents.Agents.set_role,
        artifacts.Artifacts.create,
        browser_page.last_recovery,
        browser_page.last_action,
        page.Page.wait_for_change,
        page.Page.hover,
        page.Page.click_text,
        page.Page.fill,
        page.Page.press,
        page.Page.screenshot,
        session.Browser.new_page,
        session.Browser.new_context,
        session.Browser.dispose_context,
        session.Browser.owns_process,
        cua.Cua.configure,
        cua.Cua.apps,
        cua.Cua.desktop,
        cua.Cua.clipboard,
        cua.Cua.permissions,
        cua.Cua.health,
        cua.Cua.start_recording,
        cua.Cua.stop_recording,
        cua.Cua.recording_state,
        cua_spaces.Space.screenshot,
        cua_spaces.Space.upload,
        cua_spaces.Space.download,
        cua_spaces.Computer.create,
        cua_spaces.Spaces.computers,
        discord.Discord.dm,
        discord.Discord.history,
        discord.Discord.fetch_media,
        discord.Discord.react,
        files.Files.cat,
        files.Files.ls,
        files.Files.edit,
        imagegen.Imagegen.generate,
        lcm.Lcm.grep,
        lcm.Lcm.expand,
        mail.Mail.submit,
        mcp.Events.set_filter,
        mcp.Events.clear_filter,
        mcp.Events.subscriptions,
        mcp.Channels.subscriptions,
        memory.Memory.journal,
        memory.Memory.grep,
        paperclips.Paperclips.vent,
        photon.Photon.react,
        questions.Questions.dismiss,
        remote.Remote.configure,
        run.Job.stage_outcomes,
        transcript.Transcript.grep,
        webhooks.Webhooks.delivery,
        webhooks.Webhooks.create,
        webhooks.Webhooks.rotate,
        webhooks.Webhooks.configure,
        webhooks.Webhooks.disable,
        webhooks.Webhooks.delete,
        work.Work.create,
        work.Work.delete,
        worktrees.Worktrees.create,
        # Public Record / dataclass fields read by the model or daemon wire JSON
        agent.started_by,
        agent.last_active,
        artifact.versions,
        artifact.created_at,
        artifact.updated_at,
        colab_status.authenticated,
        colab_status.email,
        mail_receipt.forwarding,
        paperclip_vent.created_at,
        paperclip_vent.resolution,
        paperclip_vent.resolved_by,
        photon_rpc_error.retryable,
        answer_record.indices,
        answer_record.custom,
        question_set.asker_name,
        question_set.target_session_id,
        question_set.target_name,
        question_set.settled_via,
        question_set.created_at,
        question_set.updated_at,
        question_set.settled_at,
        skill_resources.diagnostics,
        skill_page.encoding,
        webhook.intake_url,
        webhook.signature_header,
        webhook.signature_prefix,
    )


def _typed_dict_wire_fields(
    *,
    host_media: albedo_api.HostMedia,
    verdict: albedo_hook_command.Verdict,
    verdict_fields: albedo_hook_command.VerdictFields,
    flag_table: albedo_nix.FlagTable,
    execute: albedo_protocol.Execute,
    state: albedo_protocol.State,
    mirror_state: albedo_protocol.MirrorState,
    manifest_entry: artifacts._ManifestEntry,
    node: observation.Node,
    obs: observation.Observation,
    checklist_item: checklist.ChecklistItem,
    command_summary: commands.CommandSummary,
) -> tuple[object, ...]:
    """Reference TypedDict wire keys validated by `ty check`."""
    mime_type = host_media["mime_type"]
    block = (verdict["block"], verdict_fields.get("block"))
    halt = (verdict["halt"], verdict_fields.get("halt"))
    short = flag_table["short"]
    max_edge = execute.get("max_edge")
    originals = state.get("originals")
    tail_bytes = mirror_state.get("tail_bytes")
    hash = manifest_entry["hash"]  # noqa: A001  # TypedDict wire key name
    href = node.get("href")
    disabled = node.get("disabled")
    checked = node.get("checked")
    readonly = node.get("readonly")
    focused = node.get("focused")
    level = node.get("level")
    name_truncated = node.get("name_truncated")
    captured_at = obs["captured_at"]
    capture_ms = obs["capture_ms"]
    coverage = obs["coverage"]
    created_at = checklist_item["created_at"]
    usage = command_summary.get("usage")
    modelCallable = command_summary.get("modelCallable")  # noqa: N806  # wire key
    userTurn = command_summary.get("userTurn")  # noqa: N806  # wire key
    return (
        mime_type,
        block,
        halt,
        short,
        max_edge,
        originals,
        tail_bytes,
        hash,
        href,
        disabled,
        checked,
        readonly,
        focused,
        level,
        name_truncated,
        captured_at,
        capture_ms,
        coverage,
        created_at,
        usage,
        modelCallable,
        userTurn,
    )



def _suite_symbols(*, lsp: albedo_lsp.Lsp, fff: files._FFF) -> tuple[object, ...]:
    """albedo-suite: the model-facing LSP binding and the FFF worker id the
    backend tests read."""
    return (lsp.symbols, fff.worker_pid)


_ = (_framework_and_api_symbols, _typed_dict_wire_fields, _suite_symbols)

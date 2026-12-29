(function () {
  "use strict";

  const TOKEN_KEY = "quota_fleet_token";
  const AUTH_MODE_KEY = "quota_fleet_auth_mode";
  const JOBS_VIEW_KEY = "qf-jobs-view";
  const JOBS_VIEWS = new Set(["chain", "flat"]);
  const directionHelper =
    (typeof globalThis !== "undefined" && globalThis.__qfDirection) ||
    (typeof window !== "undefined" && window.__qfDirection) ||
    (typeof require === "function" ? require("./direction.js") : null);
  const DIRECTION_KEY = directionHelper ? directionHelper.DIRECTION_KEY : "qf-direction";
  const detectPreferredDirection = directionHelper.detectPreferredDirection;
  const resolveDirection = directionHelper.resolveDirection;
  const i18n =
    (typeof globalThis !== "undefined" && globalThis.__qfI18n) ||
    (typeof window !== "undefined" && window.__qfI18n) ||
    (typeof require === "function" ? require("./i18n.js") : null);
  const t = i18n.t;
  // L(key, params) is a message that is redrawn when the language changes (docs/17).
  const L = i18n.lazy;
  const ALL_STATUSES = [
    "draft",
    "queued",
    "claimed",
    "waiting",
    "done",
    "failed",
    "cancelled"
  ];
  const CANCELLABLE_STATUSES = new Set(["draft", "queued", "waiting"]);
  const REQUEUEABLE_STATUSES = new Set(["failed", "cancelled"]);
  const SUMMARY_STATUS_ORDER = [
    { key: "done", labelKey: "status.done" },
    { key: "claimed", labelKey: "status.claimed" },
    { key: "queued", labelKey: "status.queued" },
    { key: "waiting", labelKey: "status.waiting" },
    { key: "failed", labelKey: "status.failed" },
    { key: "cancelled", labelKey: "status.cancelled" },
    { key: "draft", labelKey: "status.draft" }
  ];

  function jobStatusLabel(value) {
    const item = SUMMARY_STATUS_ORDER.find(item => item.key === value);
    return item ? t(item.labelKey) : value;
  }

  // Keep these prefixes in sync with internal/evaluator/typed.go.
  const criterionKeys = [
    ["file_exists:", "criterion.fileExists"],
    ["file_nonempty:", "criterion.fileNonempty"],
    ["contains:", "criterion.contains"],
    ["command:", "criterion.command"]
  ];

  function criterionKeyAt(text, offset = 0) {
    const match = criterionKeys.find(([prefix]) => text.startsWith(prefix, offset));
    return match && match[1];
  }

  function describeCriterion(line) {
    const trimmed = line.trimStart();
    const key = criterionKeyAt(trimmed);
    if (!key) return line;
    return line.slice(0, line.length - trimmed.length) + t(key) + " — " + trimmed;
  }

  function describeCriteria(text) {
    return text.split("\n").map(describeCriterion).join("\n");
  }

  function describeResult(text, full = text) {
    if (!/^overall: (PASS|FAIL)\r?(?:\n|$)/.test(full) || !full.endsWith(text)) return text;
    // A truncated fallback can start inside a check or after the log marker.
    const start = full.length - text.length;
    if (start && /^[^\S\n]*agent_log_tail:[^\S\n]*$/m.test(full.slice(0, start))) return text;
    const lines = text.split("\n");
    const first = full[start - 1] === "\n" ? 0 : 1;
    for (let i = first; i < lines.length; i++) {
      if (lines[i].trim() === "agent_log_tail:") break;
      lines[i] = lines[i].replace(/^(- \[(?:PASS|FAIL)\] )(.*)/,
        (_, tag, check) => tag + describeCriterion(check));
    }
    return lines.join("\n");
  }

  function describeFailure(text, criteria = "") {
    const header = /^(?:(?:\S+ job #|parent job )\d+ failed: )?acceptance criteria failed \((\d+)\): /.exec(text);
    if (!header) return text;
    // A cancelled child carries its parent's failure, not its own criteria.
    if (header[0].startsWith("parent job ")) criteria = "";
    // Match whole criteria first because a command can contain "; " itself.
    // Chain failures may only have a truncated summary and no original criteria.
    const originals = criteria.split("\n").map(line => line.trim()).filter(Boolean)
      .sort((a, b) => b.length - a.length);
    let rest = text.slice(header[0].length);
    let result = header[0];
    for (let remaining = Number(header[1]); remaining > 1; remaining--) {
      const original = originals.find(line => rest.startsWith(line + "; "));
      let end = original ? original.length : rest.indexOf("; ");
      while (!original && end >= 0 && !criterionKeyAt(rest, end + 2)) {
        end = rest.indexOf("; ", end + 2);
      }
      if (end < 0) break;
      result += describeCriterion(rest.slice(0, end)) + "; ";
      rest = rest.slice(end + 2);
    }
    return result + describeCriterion(rest);
  }

  // ==================== Pure Chain / Tree Helpers ====================
  function buildJobForest(jobs) {
    const byId = new Map();
    if (Array.isArray(jobs)) {
      for (const j of jobs) {
        if (!j || typeof j.id !== "number" || !Number.isFinite(j.id)) {
          continue;
        }
        if (!byId.has(j.id)) {
          byId.set(j.id, j);
        }
      }
    }

    const childrenByParent = new Map();
    const obviousRoots = [];

    for (const j of byId.values()) {
      const pid = j.parent_id;
      const hasValidParent = Boolean(pid && pid !== j.id && byId.has(pid));
      if (hasValidParent) {
        if (!childrenByParent.has(pid)) {
          childrenByParent.set(pid, []);
        }
        childrenByParent.get(pid).push(j);
      } else {
        obviousRoots.push(j);
      }
    }

    for (const list of childrenByParent.values()) {
      list.sort(function (a, b) {
        return a.id - b.id;
      });
    }
    obviousRoots.sort(function (a, b) {
      return a.id - b.id;
    });

    const visited = new Set();

    function buildSubtree(job, depth, isOrphanRoot) {
      visited.add(job.id);
      const node = {
        job: job,
        depth: depth,
        isOrphanRoot: Boolean(isOrphanRoot),
        children: []
      };
      const rawChildren = childrenByParent.get(job.id) || [];
      for (const child of rawChildren) {
        if (visited.has(child.id)) {
          continue;
        }
        node.children.push(buildSubtree(child, depth + 1, false));
      }
      return node;
    }

    const forest = [];

    for (const rootJob of obviousRoots) {
      if (visited.has(rootJob.id)) {
        continue;
      }
      const isOrphanRoot = Boolean(rootJob.parent_id && rootJob.parent_id !== rootJob.id && !byId.has(rootJob.parent_id));
      forest.push(buildSubtree(rootJob, 0, isOrphanRoot));
    }

    // Any remaining unvisited jobs belong to pure parent_id cycles (e.g. A -> B -> A).
    // Break each cycle deterministically by picking the lowest unvisited ID as root.
    if (visited.size < byId.size) {
      const remaining = Array.from(byId.values())
        .filter(function (j) { return !visited.has(j.id); })
        .sort(function (a, b) { return a.id - b.id; });
      for (const cycleJob of remaining) {
        if (visited.has(cycleJob.id)) {
          continue;
        }
        forest.push(buildSubtree(cycleJob, 0, false));
      }
    }

    function maxIdInTree(node, seen) {
      if (!node || !node.job || seen.has(node.job.id)) {
        return 0;
      }
      seen.add(node.job.id);
      let maxId = node.job.id;
      for (const ch of node.children) {
        const childMax = maxIdInTree(ch, seen);
        if (childMax > maxId) {
          maxId = childMax;
        }
      }
      return maxId;
    }

    forest.sort(function (a, b) {
      const maxDiff = maxIdInTree(b, new Set()) - maxIdInTree(a, new Set());
      if (maxDiff !== 0) {
        return maxDiff;
      }
      return b.job.id - a.job.id;
    });

    return forest;
  }

  function summarizeChainProgress(rootNode) {
    const counts = {};
    let total = 0;
    const seen = new Set();

    function walk(node) {
      if (!node || !node.job || seen.has(node.job.id)) {
        return;
      }
      seen.add(node.job.id);
      total += 1;
      const st = node.job.status || "unknown";
      counts[st] = (counts[st] || 0) + 1;
      if (Array.isArray(node.children)) {
        for (const ch of node.children) {
          walk(ch);
        }
      }
    }

    walk(rootNode);
    return { total: total, counts: counts };
  }

  function formatChainProgressSummary(summary) {
    if (!summary || !summary.total) {
      return t("chain.summaryEmpty");
    }
    const counts = summary.counts || {};
    const parts = [];
    const knownKeys = new Set();
    for (const item of SUMMARY_STATUS_ORDER) {
      knownKeys.add(item.key);
      const n = counts[item.key] || 0;
      if (n > 0) {
        parts.push(t("chain.summaryItem", { label: t(item.labelKey), count: n }));
      }
    }
    for (const key of Object.keys(counts)) {
      if (!knownKeys.has(key) && counts[key] > 0) {
        parts.push(t("chain.summaryItem", { label: key, count: counts[key] }));
      }
    }
    if (parts.length === 0) {
      return t("chain.summaryTotal", { total: summary.total });
    }
    return t("chain.summaryBreakdown", {
      total: summary.total,
      parts: parts.join(t("chain.summarySeparator"))
    });
  }

  function flattenChainTree(rootNode) {
    const rows = [];
    const seen = new Set();

    function walk(node, depth, guides, isLast) {
      if (!node || !node.job || seen.has(node.job.id)) {
        return;
      }
      seen.add(node.job.id);
      rows.push({
        job: node.job,
        depth: depth,
        guides: guides.slice(),
        isLast: isLast,
        isRoot: depth === 0,
        isOrphanRoot: Boolean(node.isOrphanRoot),
        summary: depth === 0 ? summarizeChainProgress(node) : null
      });
      const kids = Array.isArray(node.children) ? node.children : [];
      for (let i = 0; i < kids.length; i += 1) {
        const childIsLast = i === kids.length - 1;
        const nextGuides = depth === 0 ? [] : guides.concat([!isLast]);
        walk(kids[i], depth + 1, nextGuides, childIsLast);
      }
    }

    walk(rootNode, 0, [], true);
    return rows;
  }

  function treeContainsStatus(rootNode, targetStatus) {
    if (!targetStatus || targetStatus === "all") {
      return true;
    }
    const seen = new Set();
    function walk(node) {
      if (!node || !node.job || seen.has(node.job.id)) {
        return false;
      }
      seen.add(node.job.id);
      if (node.job.status === targetStatus) {
        return true;
      }
      if (Array.isArray(node.children)) {
        for (const ch of node.children) {
          if (walk(ch)) {
            return true;
          }
        }
      }
      return false;
    }
    return walk(rootNode);
  }

  const CHAIN_PAGE_LIMIT = 200;
  const DEFAULT_MAX_UP_STEPS = 50;
  const DEFAULT_MAX_EXPAND_NODES = 50;
  const DEFAULT_MAX_PAGES_PER_STATUS = 50;
  const DEFAULT_EXPAND_BATCH_SIZE = 10;

  async function fetchChildrenAcrossStatuses(parentID, fetcher, options) {
    const opts = options || {};
    const pageLimit = opts.pageLimit || CHAIN_PAGE_LIMIT;
    const maxPages = opts.maxPagesPerStatus || DEFAULT_MAX_PAGES_PER_STATUS;

    const statusResults = await Promise.all(ALL_STATUSES.map(async function (st) {
      const jobs = [];
      let cursor = 0;
      let pages = 0;
      let truncated = false;
      let error = null;

      while (pages < maxPages) {
        pages += 1;
        let path = "/jobs?status=" + encodeURIComponent(st) +
          "&parent_id=" + encodeURIComponent(String(parentID)) +
          "&limit=" + encodeURIComponent(String(pageLimit));
        if (cursor > 0) {
          path += "&cursor=" + encodeURIComponent(String(cursor));
        }
        let cr;
        try {
          cr = await fetcher(path);
        } catch (err) {
          if (err && err.status === 401) {
            throw err;
          }
          error = {
            parentId: parentID,
            status: st,
            httpStatus: (err && typeof err.status === "number") ? err.status : 0,
            message: (err && err.message) ? String(err.message) : String(err || ""),
            messageKey: "chain.fetchNetworkError"
          };
          break;
        }
        if (!cr || !cr.ok || !cr.data || !Array.isArray(cr.data.jobs)) {
          error = {
            parentId: parentID,
            status: st,
            httpStatus: (cr && typeof cr.status === "number") ? cr.status : 0,
            message: (cr && cr.data && cr.data.error)
              ? String(cr.data.error)
              : (cr && !cr.ok
                ? ("HTTP " + (typeof cr.status === "number" ? cr.status : "?"))
                : ""),
            messageKey: "chain.fetchInvalidResponse"
          };
          break;
        }
        for (const cj of cr.data.jobs) {
          jobs.push(cj);
        }
        const hasMore = Boolean(cr.data.has_more);
        const nextCursor = Number(cr.data.next_cursor || 0);
        if (!hasMore) {
          break;
        }
        if (!Number.isInteger(nextCursor) || nextCursor <= cursor) {
          truncated = true;
          break;
        }
        cursor = nextCursor;
        if (pages >= maxPages) {
          truncated = true;
        }
      }

      return { jobs: jobs, truncated: truncated, error: error };
    }));

    const seen = new Set();
    const children = [];
    const errors = [];
    let truncated = false;
    for (const sr of statusResults) {
      if (sr.truncated) {
        truncated = true;
      }
      if (sr.error) {
        errors.push(sr.error);
      }
      for (const cj of sr.jobs) {
        if (!cj || typeof cj.id !== "number" || seen.has(cj.id)) {
          continue;
        }
        seen.add(cj.id);
        children.push(cj);
      }
    }
    return {
      jobs: children,
      truncated: truncated,
      errors: errors,
      hasErrors: errors.length > 0
    };
  }

  async function fetchFullJobChain(job, fetcher, options) {
    const opts = options || {};
    const maxUpSteps = opts.maxUpSteps || DEFAULT_MAX_UP_STEPS;
    const maxExpandNodes = opts.maxExpandNodes || DEFAULT_MAX_EXPAND_NODES;
    const batchSize = opts.batchSize || DEFAULT_EXPAND_BATCH_SIZE;

    const knownJobs = new Map();
    knownJobs.set(job.id, job);

    // 1. Walk upward via parent_id to locate the chain root (cycle-safe).
    let current = job;
    const seenUp = new Set([job.id]);
    const ancestorPath = [job.id];
    let steps = 0;
    let upTruncated = false;
    while (current.parent_id && Number.isInteger(current.parent_id) && current.parent_id > 0) {
      if (seenUp.has(current.parent_id)) {
        break;
      }
      if (steps >= maxUpSteps) {
        upTruncated = true;
        break;
      }
      seenUp.add(current.parent_id);
      steps += 1;
      const parentRes = await fetcher("/jobs/" + current.parent_id);
      if (!parentRes || !parentRes.ok || !parentRes.data || typeof parentRes.data.id !== "number") {
        break;
      }
      knownJobs.set(parentRes.data.id, parentRes.data);
      ancestorPath.push(parentRes.data.id);
      current = parentRes.data;
    }
    ancestorPath.reverse(); // [root, ..., parent, job]

    const expanded = new Set();
    let pagesTruncated = false;
    let currentJobChildrenTruncated = false;
    const fetchErrors = [];
    const currentJobChildrenErrors = [];

    const priorityQueue = [];
    const priorityQueued = new Set();
    const siblingQueue = [];
    const siblingQueued = new Set();

    function enqueuePriority(id) {
      if (!expanded.has(id) && !priorityQueued.has(id)) {
        priorityQueued.add(id);
        priorityQueue.push(id);
      }
    }

    function enqueueSibling(id) {
      if (!expanded.has(id) && !priorityQueued.has(id) && !siblingQueued.has(id)) {
        siblingQueued.add(id);
        siblingQueue.push(id);
      }
    }

    async function expandBatch(ids, targetQueueKind) {
      const results = await Promise.all(ids.map(function (id) {
        return fetchChildrenAcrossStatuses(id, fetcher, opts).then(function (res) {
          return { id: id, res: res };
        });
      }));
      for (const item of results) {
        if (item.res.truncated) {
          pagesTruncated = true;
          if (item.id === job.id) {
            currentJobChildrenTruncated = true;
          }
        }
        if (Array.isArray(item.res.errors) && item.res.errors.length > 0) {
          for (const errItem of item.res.errors) {
            fetchErrors.push(errItem);
            if (item.id === job.id) {
              currentJobChildrenErrors.push(errItem);
            }
          }
        }
        for (const cj of item.res.jobs) {
          if (!cj || typeof cj.id !== "number") {
            continue;
          }
          if (!knownJobs.has(cj.id)) {
            knownJobs.set(cj.id, cj);
          }
          if (targetQueueKind === "priority") {
            enqueuePriority(cj.id);
          } else {
            enqueueSibling(cj.id);
          }
        }
      }
    }

    // 2. Always expand the currently displayed job first so its direct children
    //    are guaranteed to be fetched regardless of sibling count or BFS budget.
    expanded.add(job.id);
    await expandBatch([job.id], "priority");

    // 3. Expand the ancestor spine (root -> ... -> parent) so the path to the
    //    current job and its siblings are included in the mini-tree.
    const ancestorsToExpand = ancestorPath.filter(function (id) {
      return !expanded.has(id);
    });
    for (let i = 0; i < ancestorsToExpand.length && expanded.size < maxExpandNodes; ) {
      const budget = Math.min(batchSize, maxExpandNodes - expanded.size);
      const batch = [];
      while (i < ancestorsToExpand.length && batch.length < budget) {
        const aid = ancestorsToExpand[i];
        i += 1;
        if (!expanded.has(aid)) {
          expanded.add(aid);
          batch.push(aid);
        }
      }
      if (batch.length > 0) {
        await expandBatch(batch, "sibling");
      }
    }
    for (const aid of ancestorsToExpand) {
      if (!expanded.has(aid)) {
        enqueueSibling(aid);
      }
    }

    // 4. BFS downward: prioritize descendants of the current job first,
    //    then expand remaining siblings/branches within maxExpandNodes.
    while (expanded.size < maxExpandNodes && (priorityQueue.length > 0 || siblingQueue.length > 0)) {
      const budget = Math.min(batchSize, maxExpandNodes - expanded.size);
      const priorityBatch = [];
      while (priorityQueue.length > 0 && priorityBatch.length < budget) {
        const nextID = priorityQueue.shift();
        if (!expanded.has(nextID)) {
          expanded.add(nextID);
          priorityBatch.push(nextID);
        }
      }
      if (priorityBatch.length > 0) {
        await expandBatch(priorityBatch, "priority");
        continue;
      }

      const siblingBatch = [];
      while (siblingQueue.length > 0 && siblingBatch.length < budget) {
        const nextID = siblingQueue.shift();
        if (!expanded.has(nextID)) {
          expanded.add(nextID);
          siblingBatch.push(nextID);
        }
      }
      if (siblingBatch.length > 0) {
        await expandBatch(siblingBatch, "sibling");
      }
    }

    const unexpandedIDs = new Set();
    for (const id of priorityQueue) {
      if (!expanded.has(id)) {
        unexpandedIDs.add(id);
      }
    }
    for (const id of siblingQueue) {
      if (!expanded.has(id)) {
        unexpandedIDs.add(id);
      }
    }

    const expandTruncated = unexpandedIDs.size > 0;
    const truncated = upTruncated || pagesTruncated || expandTruncated;
    const hasFetchErrors = fetchErrors.length > 0;
    const currentJobChildrenFailed = currentJobChildrenErrors.length > 0;
    const currentJobChildrenComplete = !currentJobChildrenTruncated && !currentJobChildrenFailed;

    return {
      jobs: Array.from(knownJobs.values()),
      truncated: truncated,
      upTruncated: upTruncated,
      pagesTruncated: pagesTruncated,
      currentJobChildrenTruncated: currentJobChildrenTruncated,
      expandTruncated: expandTruncated,
      unexpandedCount: unexpandedIDs.size,
      fetchErrors: fetchErrors,
      hasFetchErrors: hasFetchErrors,
      currentJobChildrenErrors: currentJobChildrenErrors,
      currentJobChildrenFailed: currentJobChildrenFailed,
      currentJobChildrenComplete: currentJobChildrenComplete
    };
  }

  function formatFetchErrorDetail(errItem) {
    if (!errItem) {
      return t("chain.fetchGenericError");
    }
    const httpStatus = Number(errItem.httpStatus || 0);
    // messageKey describes a failure that came without a message of its own.
    const msg = errItem.message
      ? String(errItem.message)
      : (errItem.messageKey ? t(errItem.messageKey) : "");
    if (httpStatus > 0) {
      if (msg && msg.indexOf("HTTP " + httpStatus) === 0) {
        return msg;
      }
      return msg ? ("HTTP " + httpStatus + " " + msg) : ("HTTP " + httpStatus);
    }
    return msg || t("chain.fetchGenericError");
  }

  function formatChainFetchErrorNotice(chainMeta) {
    if (!chainMeta || !Array.isArray(chainMeta.fetchErrors) || chainMeta.fetchErrors.length === 0) {
      return null;
    }
    const maxItems = 6;
    const items = chainMeta.fetchErrors.slice(0, maxItems).map(function (errItem) {
      const parentLabel = (errItem && errItem.parentId !== undefined && errItem.parentId !== null)
        ? ("#" + errItem.parentId)
        : t("chain.unknownParent");
      const statusLabel = (errItem && errItem.status) ? jobStatusLabel(errItem.status) : t("chain.unknownStatus");
      return parentLabel + " [" + statusLabel + ": " + formatFetchErrorDetail(errItem) + "]";
    });
    const extra = chainMeta.fetchErrors.length > maxItems
      ? t("chain.errorMore", { count: chainMeta.fetchErrors.length - maxItems })
      : "";
    return t("chain.errorNotice", {
      items: items.join(t("chain.errorSeparator")),
      extra: extra
    });
  }

  function formatDirectChildrenFetchErrorNotice(chainMeta, currentJobID) {
    if (!chainMeta || !Array.isArray(chainMeta.currentJobChildrenErrors) || chainMeta.currentJobChildrenErrors.length === 0) {
      return null;
    }
    const items = chainMeta.currentJobChildrenErrors.map(function (errItem) {
      const statusLabel = (errItem && errItem.status) ? jobStatusLabel(errItem.status) : t("chain.unknownStatus");
      return statusLabel + " [" + formatFetchErrorDetail(errItem) + "]";
    });
    const targetLabel = (currentJobID !== undefined && currentJobID !== null)
      ? t("common.jobLabel", { id: currentJobID })
      : t("chain.currentJob");
    return t("chain.directErrorNotice", {
      target: targetLabel,
      items: items.join(t("chain.errorSeparator"))
    });
  }

  function formatChainTruncationNotice(chainMeta) {
    if (!chainMeta || !chainMeta.truncated) {
      return null;
    }
    const reasons = [];
    if (chainMeta.expandTruncated) {
      reasons.push(t("chain.truncatedExpand", { count: chainMeta.unexpandedCount }));
    }
    if (chainMeta.upTruncated) {
      reasons.push(t("chain.truncatedUp"));
    }
    if (chainMeta.pagesTruncated) {
      reasons.push(t("chain.truncatedPages"));
    }
    const hasErrors = Boolean(
      chainMeta.hasFetchErrors ||
      chainMeta.currentJobChildrenFailed ||
      (Array.isArray(chainMeta.fetchErrors) && chainMeta.fetchErrors.length > 0) ||
      (Array.isArray(chainMeta.currentJobChildrenErrors) && chainMeta.currentJobChildrenErrors.length > 0)
    );
    const directNote = (chainMeta.currentJobChildrenTruncated || hasErrors)
      ? ""
      : t("chain.truncatedDirectComplete");
    return t("chain.truncatedNotice", {
      reasons: reasons.length > 0
        ? reasons.join(t("chain.truncatedSeparator"))
        : t("chain.truncatedLimit"),
      note: directNote
    });
  }

  // ==================== Pure Form Helpers (Agent / Host / Model / Pool) ====================
  function getHostsForAgent(meta, agent) {
    const allHosts = (meta && Array.isArray(meta.hosts)) ? meta.hosts : [];
    const target = String(agent || "").trim();
    if (!target || !meta || !meta.host_agents || typeof meta.host_agents !== "object") {
      return allHosts.slice();
    }
    if (Object.keys(meta.host_agents).length === 0) {
      return allHosts.slice();
    }
    return allHosts.filter(function (h) {
      const list = meta.host_agents[h];
      if (!Array.isArray(list) || list.length === 0) {
        return true;
      }
      return list.includes(target);
    });
  }

  function formatNoMatchingHostNotice(agent, filteredHosts) {
    const a = String(agent || "").trim();
    if (!a || (Array.isArray(filteredHosts) && filteredHosts.length > 0)) {
      return "";
    }
    return t("form.noMatchingHost", { agent: a });
  }

  function getModelsForHostAgent(meta, host, agent) {
    const h = String(host || "").trim();
    const a = String(agent || "").trim();
    if (!h || !a || !meta || !meta.models || typeof meta.models !== "object") {
      return [];
    }
    const byAgent = meta.models[h];
    if (!byAgent || typeof byAgent !== "object") {
      return [];
    }
    const list = byAgent[a];
    if (!Array.isArray(list)) {
      return [];
    }
    return list.filter(function (m) {
      return m && typeof m.id === "string" && m.id.trim() !== "";
    });
  }

  function formatModelOptionLabel(modelItem) {
    if (!modelItem) {
      return "";
    }
    const id = String(modelItem.id || "").trim();
    const dn = String(modelItem.display_name || "").trim();
    if (dn && dn !== id) {
      return dn + " (" + id + ")";
    }
    return id;
  }

  function deriveModelFamily(modelID) {
    const m = String(modelID || "").trim().toLowerCase();
    if (m === "gemini" || m.startsWith("gemini-")) {
      return "gemini";
    }
    if (m === "claude" || m.startsWith("claude-")) {
      return "claude";
    }
    if (m === "gpt" || m.startsWith("gpt-")) {
      return "gpt";
    }
    return "unknown";
  }

  function matchesModelFamily(model, family) {
    const canonical = deriveModelFamily(model);
    const f = String(family || "").trim().toLowerCase();
    if (!f || canonical === "unknown") {
      return false;
    }
    if (canonical === f) {
      return true;
    }
    const tokens = f.split(/[-/,_]+/);
    for (const tok of tokens) {
      if (tok && tok === canonical) {
        return true;
      }
    }
    return false;
  }

  function derivePoolForSelection(meta, agent, model) {
    const a = String(agent || "").trim().toLowerCase();
    const m = String(model || "").trim();
    if (!a || !meta || !meta.pool_rules || typeof meta.pool_rules !== "object") {
      return "";
    }
    const poolNames = Object.keys(meta.pool_rules).sort();
    for (const poolName of poolNames) {
      const rules = meta.pool_rules[poolName];
      if (!Array.isArray(rules)) {
        continue;
      }
      for (const rule of rules) {
        if (!rule || String(rule.agent || "").trim().toLowerCase() !== a) {
          continue;
        }
        const fam = String(rule.model_family || "").trim();
        if (!fam || matchesModelFamily(m, fam)) {
          return poolName;
        }
      }
    }
    return "";
  }

  function formatDerivedPoolLabel(poolName) {
    const p = String(poolName || "").trim();
    if (p) {
      return t("form.derivedPool", { pool: p });
    }
    return t("form.derivedPoolNone");
  }

  function pad2(n) {
    return String(n).padStart(2, "0");
  }

  function formatUtcOffset(date) {
    const d = date instanceof Date && !Number.isNaN(date.getTime()) ? date : new Date();
    const offsetMin = -d.getTimezoneOffset();
    if (offsetMin === 0) {
      return "UTC";
    }
    const sign = offsetMin > 0 ? "+" : "-";
    const abs = Math.abs(offsetMin);
    return "UTC" + sign + pad2(Math.floor(abs / 60)) + ":" + pad2(abs % 60);
  }

  function getDisplayTimeZone(refDate) {
    try {
      if (typeof Intl !== "undefined" && Intl && typeof Intl.DateTimeFormat === "function") {
        const resolved = Intl.DateTimeFormat().resolvedOptions();
        if (resolved && typeof resolved.timeZone === "string" && resolved.timeZone.trim() !== "") {
          const tz = resolved.timeZone.trim();
          if (tz === "Etc/UTC" || tz === "Etc/GMT" || tz === "GMT" || tz === "+00:00" || tz === "-00:00") {
            return "UTC";
          }
          if (tz.indexOf("Etc/GMT") === 0 || /^[+-]\d{2}:\d{2}$/.test(tz)) {
            return formatUtcOffset(refDate);
          }
          return tz;
        }
      }
    } catch (_err) {
      // Fall through to numeric UTC offset below.
    }
    return formatUtcOffset(refDate);
  }

  function parseValidDate(iso) {
    if (typeof iso !== "string" || iso.trim() === "") {
      return null;
    }
    const d = new Date(iso);
    return Number.isNaN(d.getTime()) ? null : d;
  }

  function formatWeeklyResetTime(iso) {
    const d = parseValidDate(iso);
    if (!d) {
      return "";
    }
    return (d.getMonth() + 1) + "/" + d.getDate() + " " + pad2(d.getHours()) + ":" + pad2(d.getMinutes());
  }

  function formatShortResetTime(iso) {
    const d = parseValidDate(iso);
    if (!d) {
      return "";
    }
    return pad2(d.getHours()) + ":" + pad2(d.getMinutes());
  }

  function formatPoolResetLabels(ps) {
    const item = ps && typeof ps === "object" ? ps : {};
    const shortWindow = (typeof item.short_window === "string" && item.short_window.trim())
      ? item.short_window.trim()
      : "5h";
    const weeklyRaw = typeof item.weekly_reset_at === "string" ? item.weekly_reset_at.trim() : "";
    const shortRaw = typeof item.short_reset_at === "string" ? item.short_reset_at.trim() : "";

    const weeklyDate = parseValidDate(weeklyRaw);
    const shortDate = parseValidDate(shortRaw);
    const weeklyFormatted = weeklyDate ? formatWeeklyResetTime(weeklyRaw) : "";
    const shortFormatted = shortDate ? formatShortResetTime(shortRaw) : "";

    const weeklyTz = weeklyDate ? getDisplayTimeZone(weeklyDate) : "";
    const shortTz = shortDate ? getDisplayTimeZone(shortDate) : "";
    const hasMixedTimeZones = Boolean(weeklyTz && shortTz && weeklyTz !== shortTz);
    const timeZone = hasMixedTimeZones ? "" : (weeklyTz || shortTz);

    let weeklyText;
    let weeklyMissing = false;
    if (weeklyFormatted) {
      const wt = (item.weekly_reset_at_approx ? ("~" + weeklyFormatted) : weeklyFormatted)
        + (hasMixedTimeZones ? (" (" + weeklyTz + ")") : "");
      weeklyText = t("dashboard.weeklyReset", { time: wt });
    } else {
      weeklyText = t("dashboard.weeklyResetMissing");
      weeklyMissing = true;
    }

    let shortText;
    let shortMissing = false;
    if (shortFormatted) {
      const st = (item.short_reset_at_approx ? ("~" + shortFormatted) : shortFormatted)
        + (hasMixedTimeZones ? (" (" + shortTz + ")") : "");
      shortText = t("dashboard.shortReset", { window: shortWindow, time: st });
    } else if (item.short_applicable === false) {
      shortText = t("dashboard.shortResetNotApplicable", { window: shortWindow });
      shortMissing = true;
    } else {
      shortText = t("dashboard.shortResetMissing", { window: shortWindow });
      shortMissing = true;
    }

    const labelText = timeZone
      ? t("dashboard.resetLabelWithTz", { tz: timeZone })
      : t("dashboard.resetLabel");

    return {
      labelText: labelText,
      timeZone: timeZone,
      weeklyTimeZone: weeklyTz,
      shortTimeZone: shortTz,
      weeklyText: weeklyText,
      weeklyMissing: weeklyMissing,
      weeklyRaw: weeklyFormatted ? weeklyRaw : "",
      shortText: shortText,
      shortMissing: shortMissing,
      shortRaw: shortFormatted ? shortRaw : ""
    };
  }

  function resolvePoolBrand(pool, provider) {
    const brands = {
      claude: ["anthropic", "claude"],
      codex: ["openai", "codex"],
      antigravity: ["antigravity", "gemini", "google", "agy"],
      muse: ["meta", "muse"]
    };
    const normalizedProvider = (provider || "").trim().toLowerCase();
    const poolName = (pool || "").toLowerCase();
    const entries = Object.entries(brands);
    const match = entries.find(([, names]) => names.includes(normalizedProvider)) ||
      entries.find(([, names]) => names.some(name => poolName.includes(name)));
    return match ? match[0] : "default";
  }

  function buildPoolBarSpec(pool) {
    if (pool.unmeasured || !Number.isFinite(pool.weekly_remaining_percent)) return null;

    const spec = { weekly: pool.weekly_remaining_percent, brand: resolvePoolBrand(pool.pool, pool.provider) };
    if (pool.short_window_disabled || pool.short_applicable === false ||
        !Number.isFinite(pool.short_remaining_percent)) return spec;

    const window = pool.short_window || "5h";
    const hours = /^([2-9]|1[0-2])h$/.exec(window);
    const ratio = pool.short_weekly_ratio_percent;
    spec.short = {
      percent: pool.short_remaining_percent,
      window: window,
      segments: hours ? Number(hours[1]) : 1,
      ratio: Number.isFinite(ratio) && ratio > 0 && ratio <= 100 ? ratio : null
    };
    return spec;
  }

  function computePoolRatioPoints(weekly, short, ratio) {
    const clamp = (value) => Math.max(0, Math.min(100, value));
    const round = (value) => Math.round(clamp(value) * 10000) / 10000;
    weekly = clamp(weekly);
    short = clamp(short);
    const drop = weekly - ratio * short / 100;
    return { weekly, short, drop: round(drop), start: round(drop + ratio) };
  }

  function isFinalLogStatus(status) {
    return status === "done" || status === "failed" || status === "cancelled";
  }

  function stripLogANSI(content) {
    return content.replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, "");
  }

  function createJobLogController({ status, fetchLog, render, onFinal, visibility,
    pollIntervalMs = 2000, schedule = setTimeout, unschedule = clearTimeout }) {
    let active = true;
    let stream = "stdout";
    let timer;
    let request;
    let data;
    let failed = false;

    function paint() {
      render({ status, stream, data, failed, paused: visibility.hidden || failed });
    }

    async function refresh() {
      if (!active) return;
      unschedule(timer);
      if (request) request.abort();
      const current = new AbortController();
      request = current;
      try {
        const next = await fetchLog(stream, current.signal);
        if (!active || current !== request) return;
        const becameFinal = status === "claimed" && isFinalLogStatus(next.job_status);
        status = next.job_status;
        data = next;
        failed = false;
        paint();
        if (becameFinal) onFinal();
      } catch (_err) {
        if (!active || current !== request) return;
        failed = true;
        paint();
      } finally {
        if (active && current === request) {
          request = undefined;
          if (status === "claimed" && !visibility.hidden) {
            timer = schedule(refresh, failed ? pollIntervalMs * 2 : pollIntervalMs);
          }
        }
      }
    }

    function visibilityChanged() {
      unschedule(timer);
      paint();
      if (!visibility.hidden && status === "claimed" && !request) void refresh();
    }

    visibility.addEventListener("visibilitychange", visibilityChanged);
    paint();
    void refresh();
    return {
      refresh,
      paint,
      select(next) {
        if (next === stream) return;
        stream = next;
        data = undefined;
        failed = false;
        paint();
        void refresh();
      },
      stop() {
        active = false;
        unschedule(timer);
        if (request) request.abort();
        visibility.removeEventListener("visibilitychange", visibilityChanged);
      }
    };
  }

  // ==================== Pure Rough Task Helpers ====================
  function roughStatusLabelKey(status) {
    switch (status) {
      case "idle": return "rough.statusIdle";
      case "running": return "rough.statusRunning";
      case "quota_waiting": return "rough.statusQuotaWaiting";
      case "paused": return "rough.statusPaused";
      case "stopped": return "rough.statusStopped";
      default: return "";
    }
  }

  function roughItemStatusLabelKey(status) {
    switch (status) {
      case "pending": return "rough.itemPending";
      case "running": return "rough.itemRunning";
      case "done": return "rough.itemDone";
      case "failed": return "rough.itemFailed";
      case "cancelled": return "rough.itemCancelled";
      default: return "";
    }
  }

  function classifyRoughDiffLine(line) {
    const s = String(line || "");
    if (s.startsWith("@@")) return "hunk";
    if (s.startsWith("+++") || s.startsWith("---") || s.startsWith("diff --git ") || s.startsWith("index ")) return "meta";
    if (s.startsWith("+")) return "add";
    if (s.startsWith("-")) return "del";
    return "ctx";
  }

  function roughRunFileURL(taskID, seq, filePath, raw) {
    const base = "/rough-tasks/" + encodeURIComponent(String(taskID || "")) + "/runs/" + encodeURIComponent(String(seq || "")) + "/files?path=" + encodeURIComponent(String(filePath || ""));
    return raw ? base + "&raw=1" : base;
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = {
      jobStatusLabel, describeCriteria, describeResult, describeFailure,
      createJobLogController,
      stripLogANSI,
      roughStatusLabelKey: roughStatusLabelKey,
      roughItemStatusLabelKey: roughItemStatusLabelKey,
      classifyRoughDiffLine: classifyRoughDiffLine,
      roughRunFileURL: roughRunFileURL,
      detectPreferredDirection: detectPreferredDirection,
      resolveDirection: resolveDirection,
      buildJobForest: buildJobForest,
      summarizeChainProgress: summarizeChainProgress,
      formatChainProgressSummary: formatChainProgressSummary,
      flattenChainTree: flattenChainTree,
      treeContainsStatus: treeContainsStatus,
      fetchChildrenAcrossStatuses: fetchChildrenAcrossStatuses,
      fetchFullJobChain: fetchFullJobChain,
      formatChainFetchErrorNotice: formatChainFetchErrorNotice,
      formatDirectChildrenFetchErrorNotice: formatDirectChildrenFetchErrorNotice,
      formatChainTruncationNotice: formatChainTruncationNotice,
      getHostsForAgent: getHostsForAgent,
      formatNoMatchingHostNotice: formatNoMatchingHostNotice,
      getModelsForHostAgent: getModelsForHostAgent,
      formatModelOptionLabel: formatModelOptionLabel,
      deriveModelFamily: deriveModelFamily,
      matchesModelFamily: matchesModelFamily,
      derivePoolForSelection: derivePoolForSelection,
      formatDerivedPoolLabel: formatDerivedPoolLabel,
      getDisplayTimeZone: getDisplayTimeZone,
      formatWeeklyResetTime: formatWeeklyResetTime,
      formatShortResetTime: formatShortResetTime,
      formatPoolResetLabels: formatPoolResetLabels,
      buildPoolBarSpec: buildPoolBarSpec,
      computePoolRatioPoints: computePoolRatioPoints,
      renderPoolBars: renderPoolBars
    };
  }

  if (typeof document === "undefined" || typeof window === "undefined") {
    return;
  }

  const notifyHelper = globalThis.__qfNotify;
  // List views that are re-fetched when a job event arrives (docs/14).
  const LIVE_ROUTES = new Set(["dashboard", "jobs", "deliveries"]);

  const state = {
    meta: null,
    status: null,
    authenticated: false,
    // renderSeq changes whenever the view is redrawn by the user; a background
    // refresh started before that is discarded.
    renderSeq: 0,
    jobLogController: null,
    rendering: 0,
    viewDirty: false,
    flatPages: 1,
    // The button of the latest unanswered "load more", and the number of clicks.
    loadMoreButton: null,
    loadMoreSeq: 0
  };

  const dom = {
    app: document.getElementById("app"),
    authGate: document.getElementById("auth-gate"),
    authForm: document.getElementById("auth-form"),
    authTokenInput: document.getElementById("auth-token-input"),
    authError: document.getElementById("auth-error"),
    btnConnectNoAuth: document.getElementById("btn-connect-no-auth"),
    btnNotify: document.getElementById("btn-notify"),
    btnRefresh: document.getElementById("btn-refresh"),
    btnToken: document.getElementById("btn-token"),
    directionSwitch: document.getElementById("direction-switch"),
    localeSwitch: document.getElementById("locale-switch"),
    metaBadges: document.getElementById("meta-badges"),
    bannerArea: document.getElementById("banner-area")
  };

  function readStoredDirection() {
    return directionHelper.readStoredDirection();
  }

  function applyDirection(dir, persist) {
    return directionHelper.applyDirection(dir, persist);
  }

  applyDirection(readStoredDirection(), false);

  // The jobs list view the user picked with the toggle (docs/07).
  function readStoredJobsView() {
    try {
      return localStorage.getItem(JOBS_VIEW_KEY);
    } catch (_err) {
      return null;
    }
  }

  function storeJobsView(jobsView) {
    try {
      localStorage.setItem(JOBS_VIEW_KEY, jobsView);
    } catch (_err) {
      // Storage may be unavailable; the URL still carries the view.
    }
  }

  // resolveJobsView returns the first valid one of: the URL's view parameter, the view
  // this history entry was already shown in, the stored choice. The default is chain.
  function resolveJobsView(searchParams) {
    const candidates = [
      searchParams && searchParams.get("view"),
      history.state && history.state.jobsView,
      readStoredJobsView()
    ];
    return candidates.find(function (v) { return JOBS_VIEWS.has(v); }) || "chain";
  }

  // Project and priority labels (docs/29); null when neither is set.
  function schedulingText(item) {
    return [item && item.project, item && item.priority].filter(Boolean).join(" / ") || null;
  }

  function el(tag, attrs, children) {
    const node = document.createElement(tag);
    if (attrs) {
      for (const key of Object.keys(attrs)) {
        const val = attrs[key];
        if (val === undefined || val === null || val === false) {
          continue;
        }
        if (key === "className") {
          node.className = String(val);
        } else if (key === "text") {
          i18n.setText(node, val);
        } else if (key === "hidden") {
          node.hidden = Boolean(val);
        } else if (key === "disabled") {
          node.disabled = Boolean(val);
        } else if (key === "checked") {
          node.checked = Boolean(val);
        } else if (key === "selected") {
          node.selected = Boolean(val);
        } else if (key === "required") {
          node.required = Boolean(val);
        } else if (key === "readOnly") {
          node.readOnly = Boolean(val);
        } else if (key === "value") {
          node.value = String(val);
        } else if (key.startsWith("on") && typeof val === "function") {
          node.addEventListener(key.slice(2).toLowerCase(), val);
        } else if (key === "dataset" && typeof val === "object") {
          for (const dk of Object.keys(val)) {
            node.dataset[dk] = String(val[dk]);
          }
        } else {
          i18n.setAttr(node, key, val);
        }
      }
    }
    if (children !== undefined && children !== null) {
      const list = Array.isArray(children) ? children : [children];
      for (const child of list) {
        if (child === undefined || child === null || child === false) {
          continue;
        }
        if (typeof child === "string" || typeof child === "number") {
          node.appendChild(document.createTextNode(String(child)));
        } else if (typeof child === "function") {
          const textNode = document.createTextNode("");
          i18n.setText(textNode, child);
          node.appendChild(textNode);
        } else {
          node.appendChild(child);
        }
      }
    }
    return node;
  }

  function navLink(href, text, className) {
    return el("a", {
      href: href,
      className: className || "",
      dataset: { nav: "true" },
      text: text
    });
  }

  function statusBadge(value) {
    const label = value || "-";
    return el("span", {
      className: "badge badge-" + String(label).replace(/[^a-zA-Z0-9_-]/g, ""),
      text: label === "cooldown" ? L("cooldown.badge") : () => jobStatusLabel(label)
    });
  }


  function workspaceConflictNode(conflict) {
    if (!conflict) return null;
    return el("div", {
      className: "small muted",
      text: L("job.workspaceConflict", {
        host: conflict.host,
        workdir: conflict.workdir,
        branch: conflict.branch,
        jobID: conflict.job_id,
        holdID: conflict.hold_id,
        since: formatTime(conflict.acquired_at)
      })
    });
  }

  function jobStatusNodes(job) {
    const nodes = [statusBadge(job.status)];
    const pre = job.precondition;
    if (pre && pre.state !== "pending") {
      const states = {
        waiting: L("precondition.waiting"),
        passed: L("precondition.passed"),
        stale: L("precondition.stale")
      };
      const state = states[pre.state] || pre.state;
      nodes.push(el("div", {
        className: "small muted",
        text: () => t("precondition.status", { state: i18n.resolve(state), reason: pre.reason || pre.code || "-" })
      }));
    }
    const gate = job.host_gate;
    if (gate && gate.reason) {
      const reasons = {
        prepare_review: L("hostGate.reasonPrepareReview"),
        prepare_backoff: L("hostGate.reasonPrepareBackoff"),
        paused: L("hostGate.reasonPaused"),
        observation_stale: L("hostGate.reasonObservationStale"),
        unreachable: L("hostGate.reasonUnreachable"),
        recovering: L("hostGate.reasonRecovering"),
        reconciling: L("hostGate.reasonReconciling"),
        host_capacity: L("hostGate.reasonHostCapacity"),
        execution_unknown: L("hostGate.reasonExecutionUnknown")
      };
      const reason = reasons[gate.reason] || gate.reason;
      const details = [];
      if (gate.observed_at) {
        details.push(L("hostGate.observed", { at: formatTime(gate.observed_at * 1000) }));
      }
      if (gate.held_since) {
        details.push(L("hostGate.since", { at: formatTime(gate.held_since * 1000) }));
      }
      if (gate.next_check_at) {
        details.push(L("hostGate.next", { at: formatTime(gate.next_check_at * 1000) }));
      }
      nodes.push(el("div", {
        className: "small muted",
        text: () => t(gate.applied ? "hostGate.status" : "hostGate.report", { reason: i18n.resolve(reason) })
      }));
      if (details.length) {
        nodes.push(el("div", { className: "small muted", text: () => details.map(i18n.resolve).join(" · ") }));
      }
    }
    if (job.workspace_conflict) {
      nodes.push(workspaceConflictNode(job.workspace_conflict));
    }
    if (job.status !== "queued" || !state.meta || state.meta.gate_mode !== "enforce") return nodes;
    const pool = job.pool || derivePoolForSelection(state.meta, job.agent, job.model);
    const summary = (state.meta.pool_summaries || []).find(function (ps) {
      return ps.pool === pool && ps.cooldown && ps.cooldown.active;
    });
    if (summary && Date.parse(summary.cooldown.until) > Date.now()) {
      nodes.push(el("div", { className: "small muted", text: L("cooldown.queued", { until: formatTime(summary.cooldown.until) }) }));
    }
    return nodes;
  }

function formatTime(iso) {
    if (!iso) {
      return "-";
    }
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) {
      return String(iso);
    }
    const pad = function (n) {
      return String(n).padStart(2, "0");
    };
    return (
      d.getFullYear() + "-" +
      pad(d.getMonth() + 1) + "-" +
      pad(d.getDate()) + " " +
      pad(d.getHours()) + ":" +
      pad(d.getMinutes()) + ":" +
      pad(d.getSeconds())
    );
  }

  function generateRequestID() {
    if (window.crypto && typeof window.crypto.randomUUID === "function") {
      return "ui-" + window.crypto.randomUUID();
    }
    const bytes = new Uint8Array(16);
    if (window.crypto && typeof window.crypto.getRandomValues === "function") {
      window.crypto.getRandomValues(bytes);
    } else {
      for (let i = 0; i < bytes.length; i += 1) {
        bytes[i] = Math.floor(Math.random() * 256);
      }
    }
    let hex = "";
    for (let i = 0; i < bytes.length; i += 1) {
      hex += bytes[i].toString(16).padStart(2, "0");
    }
    return "ui-" + hex;
  }

  function getStoredToken() {
    return sessionStorage.getItem(TOKEN_KEY) || "";
  }

  function isNoAuthMode() {
    return sessionStorage.getItem(AUTH_MODE_KEY) === "none";
  }

  function hasCredentialsConfigured() {
    return getStoredToken() !== "" || isNoAuthMode();
  }

  function clearBanner() {
    dom.bannerArea.replaceChildren();
  }

  function showBanner(kind, message, extraNode) {
    const box = el("div", { className: "alert alert-" + kind }, [
      el("div", { text: message }),
      extraNode || null
    ]);
    dom.bannerArea.replaceChildren(box);
  }

  // i18nError carries its message function, so that the error can be redrawn.
  function i18nError(message) {
    const err = new Error(i18n.resolve(message));
    err.localized = message;
    return err;
  }

  function errorText(err) {
    if (err && err.localized) {
      return i18n.resolve(err.localized);
    }
    return err ? err.message : String(err);
  }

  // errorAlert is the message "key: <error>" for a caught error.
  function errorAlert(key, err) {
    return function () {
      return t(key, { message: errorText(err) });
    };
  }

  function showAuthGate(errorMessage) {
    stopJobLog();
    state.authenticated = false;
    dom.app.hidden = true;
    dom.authGate.hidden = false;
    dom.authTokenInput.value = getStoredToken();
    if (errorMessage) {
      i18n.setText(dom.authError, errorMessage);
      dom.authError.hidden = false;
    } else {
      i18n.setText(dom.authError, "");
      dom.authError.hidden = true;
    }
    dom.authTokenInput.focus();
  }

  function hideAuthGate() {
    dom.authGate.hidden = true;
    dom.app.hidden = false;
    i18n.setText(dom.authError, "");
    dom.authError.hidden = true;
  }

  async function apiFetch(path, options) {
    const opts = options ? Object.assign({}, options) : {};
    const headers = new Headers(opts.headers || {});
    headers.set("Accept", "application/json");
    const token = getStoredToken();
    if (token) {
      headers.set("Authorization", "Bearer " + token);
    }
    if (opts.body !== undefined && !headers.has("Content-Type")) {
      headers.set("Content-Type", "application/json");
    }
    opts.headers = headers;

    const resp = await fetch(path, opts);
    let data = null;
    const text = await resp.text();
    if (text) {
      try {
        data = JSON.parse(text);
      } catch (_err) {
        data = { raw: text };
      }
    }

    if (resp.status === 401) {
      if (opts.signal) opts.signal.throwIfAborted();
      const msg = (data && data.error) ? data.error : L("auth.required");
      showAuthGate(msg);
      const err = i18nError(msg);
      err.status = 401;
      err.data = data;
      throw err;
    }

    return { ok: resp.ok, status: resp.status, data: data };
  }

  // errorMessageFromResp returns the server's error message, or else the message of
  // fallbackKey with the HTTP status.
  function errorMessageFromResp(res, fallbackKey, params) {
    return function () {
      if (res && res.data && res.data.error) {
        return String(res.data.error);
      }
      return t(fallbackKey, params) + " (HTTP " + (res ? res.status : "?") + ")";
    };
  }

  async function refreshHeaderMeta() {
    try {
      const results = await Promise.all([
        apiFetch("/meta"),
        apiFetch("/status")
      ]);
      if (results[0].ok && results[0].data) {
        state.meta = results[0].data;
      }
      if (results[1].ok && results[1].data) {
        state.status = results[1].data;
      }
      renderMetaBadges();
    } catch (_err) {
      // 401 is handled in apiFetch; other errors are surfaced by individual views.
    }
  }

  function renderMetaBadges() {
    const items = [];
    if (state.status && state.status.instance_id) {
      items.push(el("span", { className: "badge", text: "id: " + state.status.instance_id }));
    }
    if (state.meta && state.meta.gate_mode) {
      items.push(el("span", { className: "badge", text: "gate: " + state.meta.gate_mode }));
    }
    if (state.meta && state.meta.evaluator_mode) {
      items.push(el("span", { className: "badge", text: "eval: " + state.meta.evaluator_mode }));
    }
    dom.metaBadges.replaceChildren.apply(dom.metaBadges, items);
  }

  function parseRoute(urlObj) {
    const p = urlObj.pathname;
    if (p === "/ui" || p === "/ui/") {
      return { name: "dashboard" };
    }
    if (p === "/ui/jobs") {
      return { name: "jobs", search: urlObj.searchParams };
    }
    if (p === "/ui/jobs/new") {
      return { name: "new-job" };
    }
    if (p === "/ui/rough-tasks") {
      return { name: "rough-tasks", search: urlObj.searchParams };
    }
    const roughMatch = p.match(/^\/ui\/rough-tasks\/([^/]+)$/);
    if (roughMatch) {
      return { name: "rough-task-detail", id: decodeURIComponent(roughMatch[1]) };
    }
    const jobMatch = p.match(/^\/ui\/jobs\/([^/]+)$/);
    if (jobMatch) {
      return { name: "job-detail", id: decodeURIComponent(jobMatch[1]) };
    }
    const runMatch = p.match(/^\/ui\/chains\/([^/]+)$/);
    if (runMatch) {
      return { name: "chain-detail", id: decodeURIComponent(runMatch[1]) };
    }
    if (p === "/ui/gate/held") {
      return { name: "held", search: urlObj.searchParams };
    }
    if (p === "/ui/gate/decisions") {
      return { name: "decisions", search: urlObj.searchParams };
    }
    if (p === "/ui/deliveries") {
      return { name: "deliveries", search: urlObj.searchParams };
    }
    if (p === "/ui/agents") {
      return { name: "agents" };
    }
    if (p === "/ui/review-outcomes") {
      return { name: "review-outcomes" };
    }
    if (p === "/ui/approvals") {
      return { name: "approvals" };
    }
    if (p === "/ui/usage") {
      return { name: "usage" };
    }
    return { name: "not-found", path: p };
  }

  function updateActiveNav(routeName) {
    const links = document.querySelectorAll(".nav-link[data-route]");
    for (const link of links) {
      const target = link.getAttribute("data-route");
      const active = target === routeName ||
        (routeName === "job-detail" && target === "jobs") ||
        (routeName === "rough-task-detail" && target === "rough-tasks");
      link.classList.toggle("active", active);
    }
  }

  function navigate(href, replace) {
    clearBanner();
    if (replace) {
      history.replaceState(null, "", href);
    } else {
      history.pushState(null, "", href);
    }
    void renderCurrentRoute();
  }

  function setLoading(title) {
    dom.app.replaceChildren(
      el("div", { className: "page-header" }, [el("h1", { text: title })]),
      el("div", { className: "card empty-state", text: L("common.loading") })
    );
  }

  async function renderCurrentRoute() {
    stopJobLog();
    if (!hasCredentialsConfigured()) {
      showAuthGate("");
      return;
    }
    hideAuthGate();

    const urlObj = new URL(window.location.href);
    const route = parseRoute(urlObj);
    updateActiveNav(route.name);

    state.renderSeq += 1;
    const seq = state.renderSeq;
    state.rendering += 1;
    state.viewDirty = false;
    try {
      switch (route.name) {
        case "dashboard":
          await renderDashboard();
          break;
        case "jobs":
          await renderJobsList(route.search);
          break;
        case "new-job":
          await renderNewJobForm();
          break;
        case "rough-tasks":
          await renderRoughTasksList();
          break;
        case "rough-task-detail":
          await renderRoughTaskDetail(route.id);
          break;
        case "chain-detail":
          await renderChainDetail(route.id);
          break;
        case "job-detail":
          await renderJobDetail(route.id);
          break;
        case "held":
          await renderHeldJobs(route.search);
          break;
        case "decisions":
          await renderGateDecisions(route.search);
          break;
        case "deliveries":
          await renderDeliveries(route.search);
          break;
        case "agents":
          await renderAgentVersions();
          break;
        case "review-outcomes":
          await renderReviewOutcomes();
          break;
        case "approvals":
          await renderApprovals();
          break;
        case "usage":
          await renderUsageConsumption();
          break;
        default:
          dom.app.replaceChildren(
            el("div", { className: "card" }, [
              el("h1", { text: L("page.notFound") }),
              el("p", { className: "muted", text: route.path }),
              navLink("/ui/", L("page.backToDashboard"), "btn btn-primary")
            ])
          );
      }
      state.authenticated = true;
    } catch (err) {
      if (seq !== state.renderSeq || (err && err.status === 401)) {
        return;
      }
      dom.app.replaceChildren(
        el("div", { className: "alert alert-error", text: errorAlert("common.error", err) })
      );
    } finally {
      state.rendering -= 1;
    }
  }

  // ==================== Live list refresh (job events) ====================
  function isEditingView() {
    const active = document.activeElement;
    const focused = Boolean(active && dom.app.contains(active) && /^(INPUT|SELECT|TEXTAREA)$/.test(active.tagName));
    return focused || state.viewDirty;
  }

  // True while the displayed list waits for another page; redrawing it would drop that page.
  function isLoadingMore() {
    return Boolean(state.loadMoreButton && state.loadMoreButton.isConnected);
  }

  // refreshListView redraws the current list view without a loading placeholder.
  // It returns false when it has to be retried later (a render, "load more" or user input
  // is in progress).
  async function refreshListView() {
    const route = parseRoute(new URL(window.location.href));
    if (!LIVE_ROUTES.has(route.name) || dom.app.hidden || !hasCredentialsConfigured()) {
      return true;
    }
    if (state.rendering > 0 || isLoadingMore() || isEditingView()) {
      return false;
    }
    const seq = state.renderSeq;
    const loadMoreSeq = state.loadMoreSeq;
    const view = {
      isStale: function () {
        return seq !== state.renderSeq || loadMoreSeq !== state.loadMoreSeq ||
          dom.app.hidden || isEditingView();
      }
    };
    if (route.name === "dashboard") {
      await renderDashboard(view);
    } else if (route.name === "jobs") {
      await renderJobsList(route.search, view);
    } else {
      await renderDeliveries(route.search, view);
    }
    // Retry a refresh of this view that was dropped for "load more" or user input.
    return !(seq === state.renderSeq && (loadMoreSeq !== state.loadMoreSeq || isEditingView()));
  }

  // ==================== 1. Dashboard (/ui/) ====================
  // view is set only for a background refresh (see refreshListView).
  function svgElement(tag, attrs) {
    const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
    for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
    return node;
  }

  function poolBarSVG(className, height) {
    return svgElement("svg", {
      class: className, viewBox: "0 0 100 " + height,
      preserveAspectRatio: "none", "aria-hidden": "true"
    });
  }

  function poolBarLine(className, x1, x2, height) {
    return svgElement("line", {
      class: className, x1: x1, y1: 0, x2: x2, y2: height,
      "vector-effect": "non-scaling-stroke"
    });
  }

  function renderPoolBar(percent, label, labelKey, segments, brand, id, wall) {
    const width = Math.min(100, Math.max(0, percent));
    const svg = poolBarSVG("pool-bar-svg", 10);
    let gradientFill;
    if (brand === "antigravity") {
      const defs = svgElement("defs", {});
      const gradient = svgElement("linearGradient", {
        id: id, gradientUnits: "userSpaceOnUse", x1: 0, x2: 100, y1: 0, y2: 0
      });
      ["#4285f4", "#9b72cb", "#d96570"].forEach((color, index) => {
        gradient.append(svgElement("stop", { offset: index / 2, "stop-color": color }));
      });
      defs.append(gradient);
      svg.append(defs);
      gradientFill = "url(#" + id + ")";
    }
    const fill = svgElement("rect", {
      class: "pool-bar-fill", width: wall ? wall.usable : width, height: 10
    });
    if (gradientFill) fill.setAttribute("fill", gradientFill);
    if (wall) {
      const blocked = svgElement("rect", {
        class: "pool-bar-fill pool-bar-blocked", x: 0, width: wall.x, height: 10
      });
      if (gradientFill) blocked.setAttribute("fill", gradientFill);
      svg.append(blocked);
      fill.setAttribute("x", wall.x);
    }
    svg.append(fill);
    for (let segment = 1; segment < segments; segment++) {
      const x = 100 * segment / segments;
      svg.append(poolBarLine("pool-bar-tick", x, x, 10));
    }
    if (wall) svg.append(poolBarLine("pool-bar-wall", wall.x, wall.x, 10));

    return el("div", {
      className: "pool-bar",
      role: "meter",
      "aria-label": L(labelKey),
      "aria-valuemin": 0,
      "aria-valuemax": 100,
      "aria-valuenow": width,
      "aria-valuetext": wall ? L("dashboard.shortWeeklyAvailable", {
        remaining: percent, usable: Math.round(wall.usable * 10) / 10
      }) : percent + "%"
    }, [
      svg,
      el("div", { className: "pool-bar-overlay" }, [
        el("span", { text: label }),
        el("span", { text: percent + "%" })
      ])
    ]);
  }

  function renderPoolBars(pool, index) {
    const spec = buildPoolBarSpec(pool);
    if (!spec) return null;

    const id = "qf-pool-gradient-" + index;
    const bars = el("div", { className: "pool-bars pool-brand-" + spec.brand }, [
      renderPoolBar(spec.weekly, L("dashboard.barWeekly"), "dashboard.weeklyRemaining", 7, spec.brand, id + "-weekly")
    ]);
    if (!spec.short) return bars;

    const { percent, window, segments, ratio } = spec.short;
    const connector = poolBarSVG("pool-bar-connector", 48);
    let dot, caption, wall;
    if (ratio !== null) {
      const { weekly, short, drop, start } = computePoolRatioPoints(spec.weekly, percent, ratio);
      if (window === "5h" && short > 0) {
        const usable = Math.min(short, 100 * weekly / ratio);
        const x = short - usable;
        // Ignore floating-point noise when the weekly allowance exactly covers the remainder.
        if (weekly === 0 || x > 1e-10) wall = { x, usable };
      }
      connector.append(
        poolBarLine("pool-window-line", start, 100, 48),
        poolBarLine("pool-ratio-line", drop, 0, 48),
        poolBarLine("pool-ratio-line", weekly, short, 48)
      );
      dot = el("span", { className: "pool-ratio-dot", "aria-hidden": "true" });
      dot.style.left = drop + "%";
      caption = el("span", {
        className: ratio > 20 ? "pool-ratio-caption pool-ratio-caption-left" : "pool-ratio-caption",
        title: pool.short_weekly_ratio_source,
        text: L("dashboard.shortRatioHint", { window: window, ratio: ratio })
      });
    } else {
      connector.append(poolBarLine("pool-connector-line", 0, 0, 48));
    }
    bars.append(
      el("div", { className: "pool-bar-connector-wrap" }, [connector, dot, caption]),
      renderPoolBar(percent, window, "dashboard.shortRemaining", segments, spec.brand, id + "-short", wall)
    );
    return bars;
  }

  async function renderDashboard(view) {
    if (!view) {
      setLoading(L("dashboard.title"));
    }
    const [statusRes, metaRes, claimedRes, heldRes, delivRes] = await Promise.all([
      apiFetch("/status"),
      apiFetch("/meta"),
      apiFetch("/jobs?status=claimed&desc=true&limit=20"),
      apiFetch("/gate/held?status=held&limit=20"),
      apiFetch("/deliveries?status=all&limit=10")
    ]);

    if (!statusRes.ok) {
      throw i18nError(errorMessageFromResp(statusRes, "common.statusFetchFailed"));
    }
    state.status = statusRes.data;
    if (metaRes.ok && metaRes.data) {
      state.meta = metaRes.data;
    }
    renderMetaBadges();

    const counts = (statusRes.data && statusRes.data.counts) || {};
    const statCards = ALL_STATUSES.map(function (st) {
      return el("a", {
        href: "/ui/jobs?status=" + encodeURIComponent(st),
        className: "stat-card",
        dataset: { nav: "true" }
      }, [
        el("div", { className: "stat-label", text: () => jobStatusLabel(st) }),
        el("div", { className: "stat-value", text: String(counts[st] || 0) })
      ]);
    });
    statCards.push(
      el("div", { className: "stat-card" }, [
        el("div", { className: "stat-label", text: L("dashboard.total") }),
        el("div", { className: "stat-value", text: String(statusRes.data.total || 0) })
      ])
    );

    const sections = [
      el("div", { className: "page-header" }, [
        el("h1", { text: L("dashboard.title") }),
        el("div", { className: "btn-row" }, [
          navLink("/ui/jobs/new", L("common.newJobButton"), "btn btn-primary")
        ])
      ]),
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("dashboard.statusCounts") }),
        el("div", { className: "stat-grid" }, statCards)
      ])
    ];

    if (state.meta && Array.isArray(state.meta.pool_summaries) && state.meta.pool_summaries.length > 0) {
      const poolCards = state.meta.pool_summaries.map(function (ps, index) {
        const lines = [];
        if (ps.unmeasured) {
          if (ps.status !== "cooldown") {
            lines.push(el("div", { className: "small muted", text: L("dashboard.unmeasured") }));
            lines.push(el("div", { className: "pool-resets small" }, [
              el("span", { className: "pool-reset-label", text: L("dashboard.resetLabel") }),
              el("span", { className: "pool-reset-item is-missing", text: L("dashboard.resetNone") })
            ]));
          }
        } else {
          const bars = renderPoolBars(ps, index);
          if (bars) lines.push(bars);
          const resets = formatPoolResetLabels(ps);
          lines.push(el("div", { className: "pool-resets small" }, [
            el("span", {
              className: "pool-reset-label",
              text: function () { return formatPoolResetLabels(ps).labelText; }
            }),
            el("span", {
              className: resets.weeklyMissing ? "pool-reset-item is-missing" : "pool-reset-item mono",
              title: resets.weeklyRaw || null,
              text: function () { return formatPoolResetLabels(ps).weeklyText; }
            }),
            el("span", {
              className: resets.shortMissing ? "pool-reset-item is-missing" : "pool-reset-item mono",
              title: resets.shortRaw || null,
              text: function () { return formatPoolResetLabels(ps).shortText; }
            })
          ]));
          if (ps.measured_at) {
            lines.push(el("div", { className: "small muted" }, [
              L("dashboard.measuredAt"),
              el("span", { className: "mono small", text: formatTime(ps.measured_at) })
            ]));
          }
        }
        if (ps.cooldown && ps.cooldown.active) {
          const cd = ps.cooldown;
          lines.push(el("div", { className: "small", text: function () {
            return t("cooldown.until", {
              until: formatTime(cd.until),
              minutes: Math.max(0, Math.ceil((Date.parse(cd.until) - Date.now()) / 60000))
            });
          } }));
          const details = [L("cooldown.hits", { hits: cd.consecutive_hits })];
          if (cd.last_job_id) {
            details.push(" · ", navLink("/ui/jobs/" + cd.last_job_id, "#" + cd.last_job_id, "mono"));
          }
          lines.push(el("div", { className: "small" }, details));
          if ((state.meta.scopes || []).includes("operate")) {
            let clearing = false;
            const button = el("button", {
              type: "button",
              className: "btn btn-sm",
              text: L("cooldown.clear"),
              onClick: async function () {
                if (clearing || !window.confirm(t("cooldown.confirm", { pool: ps.pool }))) return;
                clearing = true;
                button.setAttribute("aria-disabled", "true");
                try {
                  const response = await apiFetch("/gate/cooldowns/" + encodeURIComponent(ps.pool), { method: "DELETE" });
                  if (!response.ok) {
                    showBanner("error", errorMessageFromResp(response, "cooldown.clearFailed"));
                    return;
                  }
                  if (location.pathname === "/ui" || location.pathname === "/ui/") await renderDashboard();
                } catch (_) {
                  showBanner("error", L("cooldown.clearFailed"));
                } finally {
                  clearing = false;
                  button.removeAttribute("aria-disabled");
                }
              }
            });
            lines.push(button);
          }
        }
        if (ps.reason && ps.status !== "cooldown") {
          lines.push(el("div", { className: "small muted", text: ps.reason }));
        }
        return el("div", { className: "pool-card" }, [
          el("div", { className: "pool-header" }, [
            el("strong", { text: ps.pool }),
            statusBadge(ps.status)
          ]),
          ...lines
        ]);
      });
      sections.push(
        el("section", { className: "section" }, [
          el("h2", { className: "section-title", text: L("dashboard.poolSummary") }),
          el("div", { className: "pool-grid" }, poolCards)
        ])
      );
    }

    const claimedJobs = (claimedRes.ok && claimedRes.data && claimedRes.data.jobs) || [];
    sections.push(
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("dashboard.runningJobs", { count: claimedJobs.length }) }),
        buildJobsTable(claimedJobs, L("dashboard.noRunningJobs"))
      ])
    );

    const heldItems = (heldRes.ok && heldRes.data && heldRes.data.held) || [];
    sections.push(
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("dashboard.heldJobs", { count: heldItems.length }) }),
        buildHeldSummaryTable(heldItems)
      ])
    );

    const deliveries = (delivRes.ok && delivRes.data && delivRes.data.jobs) || [];
    sections.push(
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("dashboard.recentDeliveries", { count: deliveries.length }) }),
        buildDeliveriesTable(deliveries, null)
      ])
    );

    if (view && (view.isStale() || !claimedRes.ok || !heldRes.ok || !delivRes.ok)) {
      return;
    }
    dom.app.replaceChildren.apply(dom.app, sections);
  }

  function formatAge(seconds) {
    const s = Math.max(0, Math.floor(Number(seconds) || 0));
    const d = Math.floor(s / 86400);
    const h = Math.floor(s / 3600) % 24;
    const m = Math.floor(s / 60) % 60;
    if (d > 0) return d + "d " + h + "h";
    if (h > 0) return h + "h " + m + "m";
    if (m > 0) return m + "m";
    return s + "s";
  }

  // The creation time and age of a hold.
  function heldTimeCell(h) {
    return el("td", { className: "mono small muted" }, [
      el("div", { text: formatTime(h.created_at) }),
      el("div", { text: L("held.age", { age: formatAge(h.held_seconds) }) })
    ]);
  }

  // What tells holds of the same title apart: parent, supersede key and cancel reason.
  function heldContextNodes(h) {
    const nodes = [];
    if (h.parent_id) {
      nodes.push(el("div", { className: "small" }, [
        navLink("/ui/jobs/" + h.parent_id, function () {
          return t("held.parent", { id: h.parent_id, status: jobStatusLabel(h.parent_status) });
        })
      ]));
    }
    if (h.supersede_key) {
      nodes.push(el("div", { className: "small mono", text: L("held.supersedeKey", { key: h.supersede_key }) }));
    }
    if (h.cancel_reason) {
      nodes.push(el("div", { className: "small muted", text: L("held.cancelReason", { reason: h.cancel_reason }) }));
    }
    return nodes;
  }

  function buildHeldSummaryTable(items) {
    if (!items || items.length === 0) {
      return el("div", { className: "card empty-state", text: L("dashboard.noHeldJobs") });
    }
    const rows = items.map(function (h) {
      const title = (h.payload && h.payload.title) ? h.payload.title : L("common.noTitle");
      return el("tr", null, [
        el("td", { className: "mono" }, [navLink("/ui/gate/held", h.id)]),
        el("td", null, [el("div", { text: title })].concat(heldContextNodes(h))),
        el("td", { text: h.pool || "-" }),
        el("td", null, [
          el("div", { text: h.reason || "-" }),
          workspaceConflictNode(h.workspace_conflict)
        ]),
        heldTimeCell(h)
      ]);
    });
    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [
          el("tr", null, [
            el("th", { text: L("field.heldID") }),
            el("th", { text: L("column.title") }),
            el("th", { text: L("column.pool") }),
            el("th", { text: L("column.holdReason") }),
            el("th", { text: L("column.createdAt") })
          ])
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  function buildJobsTable(jobs, emptyText) {
    if (!jobs || jobs.length === 0) {
      return el("div", { className: "card empty-state", text: emptyText || L("jobs.empty") });
    }
    const rows = jobs.map(function (j) {
      const agentHost = (j.agent || "-") + " / " + (j.host || "-");
      const parentCell = j.parent_id
        ? navLink("/ui/jobs/" + j.parent_id, "#" + j.parent_id, "mono")
        : el("span", { className: "muted", text: "-" });
      return el("tr", null, [
        el("td", { className: "mono" }, [navLink("/ui/jobs/" + j.id, "#" + j.id)]),
        el("td", null, [navLink("/ui/jobs/" + j.id, j.title || L("common.untitled"))]),
        el("td", null, jobStatusNodes(j)),
        el("td", { className: "mono", text: agentHost }),
        el("td", { className: "mono small muted", text: formatTime(j.created_at) }),
        el("td", null, [parentCell])
      ]);
    });
    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [
          el("tr", null, [
            el("th", { text: L("field.id") }),
            el("th", { text: L("column.title") }),
            el("th", { text: L("column.status") }),
            el("th", { text: L("field.agentHost") }),
            el("th", { text: L("column.createdAt") }),
            el("th", { text: L("column.parentJob") })
          ])
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  function buildTreePrefix(guides, isLast) {
    const items = [];
    for (let i = 0; i < guides.length; i += 1) {
      items.push(el("span", {
        className: guides[i] ? "tree-guide tree-guide-line" : "tree-guide"
      }));
    }
    items.push(el("span", {
      className: isLast ? "tree-branch tree-branch-last" : "tree-branch tree-branch-mid"
    }));
    return el("span", { className: "tree-prefix", "aria-hidden": "true" }, items);
  }

  function buildChainJobsTable(forest, emptyText) {
    if (!forest || forest.length === 0) {
      return el("div", { className: "card empty-state", text: emptyText || L("jobs.noMatch") });
    }
    const rows = [];
    for (const rootNode of forest) {
      const flatRows = flattenChainTree(rootNode);
      for (const item of flatRows) {
        const j = item.job;
        const agentHost = (j.agent || "-") + " / " + (j.host || "-");
        const lineChildren = [
          navLink("/ui/jobs/" + j.id, "#" + j.id, "mono"),
          navLink("/ui/jobs/" + j.id, j.title || L("common.untitled"))
        ];
        if (schedulingText(j)) {
          lineChildren.push(el("span", { className: "small muted mono", text: schedulingText(j) }));
        }
        if (item.isOrphanRoot && j.parent_id) {
          lineChildren.push(
            el("span", { className: "chain-orphan-note" }, [
              L("chain.orphanBefore"),
              navLink("/ui/jobs/" + j.parent_id, "#" + j.parent_id, "mono"),
              L("chain.orphanAfter")
            ])
          );
        }

        const nodeMainChildren = [
          el("div", { className: "chain-node-line" }, lineChildren)
        ];
        if (item.isRoot && item.summary) {
          nodeMainChildren.push(
            el("div", {
              className: "chain-summary",
              text: function () { return formatChainProgressSummary(item.summary); }
            })
          );
        }

        const cellChildren = [];
        if (item.depth > 0) {
          cellChildren.push(buildTreePrefix(item.guides, item.isLast));
        }
        cellChildren.push(el("div", { className: "chain-node-main" }, nodeMainChildren));

        rows.push(el("tr", { className: item.isRoot ? "chain-root-row" : "chain-child-row" }, [
          el("td", null, [el("div", { className: "chain-node-cell" }, cellChildren)]),
          el("td", null, jobStatusNodes(j)),
          el("td", { className: "mono", text: agentHost }),
          el("td", { className: "mono small muted", text: formatTime(j.created_at) })
        ]));
      }
    }

    return el("div", { className: "table-wrap" }, [
      el("table", { className: "chain-table" }, [
        el("thead", null, [
          el("tr", null, [
            el("th", { scope: "col", text: L("chain.tableHeading") }),
            el("th", { scope: "col", text: L("column.status") }),
            el("th", { scope: "col", text: L("field.agentHost") }),
            el("th", { scope: "col", text: L("column.createdAt") })
          ])
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  // ==================== 2. Jobs List (/ui/jobs) ====================
  async function renderJobsList(searchParams, view) {
    const activeView = resolveJobsView(searchParams);
    if (!view) {
      // Back, reload and refresh keep this view even if the stored choice changes later.
      history.replaceState({ jobsView: activeView }, "");
    }
    const requestedStatus = (searchParams && searchParams.get("status")) || (activeView === "chain" ? "all" : "queued");
    const activeStatus = activeView === "chain"
      ? (requestedStatus === "all" || ALL_STATUSES.includes(requestedStatus) ? requestedStatus : "all")
      : (ALL_STATUSES.includes(requestedStatus) ? requestedStatus : "queued");
    const filterAgent = (searchParams && searchParams.get("agent")) || "";
    const filterHost = (searchParams && searchParams.get("host")) || "";
    const filterQ = (searchParams && searchParams.get("q")) || "";

    if (!view) {
      setLoading(L("jobs.title"));
    }

    function buildJobsURL(view, st, ag, ho, q) {
      const sp = new URLSearchParams();
      sp.set("view", view);
      if (view === "chain") {
        if (st && st !== "all") {
          sp.set("status", st);
        }
      } else {
        sp.set("status", ALL_STATUSES.includes(st) ? st : "queued");
      }
      if (ag) sp.set("agent", ag);
      if (ho) sp.set("host", ho);
      if (q) sp.set("q", q);
      return "/ui/jobs?" + sp.toString();
    }

    let statusRes;
    let metaRes;
    let loadedJobs = [];
    let nextCursor = 0;
    let hasMore = false;
    let flatParams = null;
    const truncatedStatuses = [];

    if (activeView === "chain") {
      const statusFetches = ALL_STATUSES.map(function (st) {
        const sp = new URLSearchParams();
        sp.set("status", st);
        sp.set("desc", "true");
        sp.set("limit", "100");
        if (filterAgent) sp.set("agent", filterAgent);
        if (filterHost) sp.set("host", filterHost);
        if (filterQ) sp.set("q", filterQ);
        return apiFetch("/jobs?" + sp.toString()).then(function (res) {
          return { status: st, res: res };
        });
      });

      const results = await Promise.all([
        apiFetch("/status"),
        apiFetch("/meta"),
        ...statusFetches
      ]);
      statusRes = results[0];
      metaRes = results[1];
      const listResults = results.slice(2);

      if (!statusRes.ok) {
        throw i18nError(errorMessageFromResp(statusRes, "common.statusFetchFailed"));
      }
      for (const item of listResults) {
        if (!item.res.ok) {
          throw i18nError(errorMessageFromResp(item.res, "jobs.statusListFetchFailed", {
            get status() { return jobStatusLabel(item.status); }
          }));
        }
        const jobs = (item.res.data && Array.isArray(item.res.data.jobs)) ? item.res.data.jobs : [];
        loadedJobs = loadedJobs.concat(jobs);
        if (item.res.data && item.res.data.has_more) {
          truncatedStatuses.push(item.status);
        }
      }
    } else {
      flatParams = new URLSearchParams();
      flatParams.set("status", activeStatus);
      flatParams.set("desc", "true");
      flatParams.set("limit", "50");
      if (filterAgent) flatParams.set("agent", filterAgent);
      if (filterHost) flatParams.set("host", filterHost);
      if (filterQ) flatParams.set("q", filterQ);

      const results = await Promise.all([
        apiFetch("/status"),
        apiFetch("/meta"),
        apiFetch("/jobs?" + flatParams.toString())
      ]);
      statusRes = results[0];
      metaRes = results[1];
      const jobsRes = results[2];

      if (!statusRes.ok) {
        throw i18nError(errorMessageFromResp(statusRes, "common.statusFetchFailed"));
      }
      if (!jobsRes.ok) {
        throw i18nError(errorMessageFromResp(jobsRes, "jobs.listFetchFailed"));
      }
      loadedJobs = (jobsRes.data && jobsRes.data.jobs) ? jobsRes.data.jobs.slice() : [];
      nextCursor = jobsRes.data ? jobsRes.data.next_cursor : 0;
      hasMore = Boolean(jobsRes.data && jobsRes.data.has_more);

      // A background refresh keeps the pages the user had already loaded.
      for (let page = 1; view && page < state.flatPages && hasMore && nextCursor; page += 1) {
        const pageParams = new URLSearchParams(flatParams.toString());
        pageParams.set("cursor", String(nextCursor));
        const pageRes = await apiFetch("/jobs?" + pageParams.toString());
        if (!pageRes.ok) {
          throw i18nError(errorMessageFromResp(pageRes, "jobs.listFetchFailed"));
        }
        loadedJobs = loadedJobs.concat((pageRes.data && pageRes.data.jobs) || []);
        nextCursor = pageRes.data ? pageRes.data.next_cursor : 0;
        hasMore = Boolean(pageRes.data && pageRes.data.has_more);
      }
    }

    state.status = statusRes.data;
    if (metaRes.ok && metaRes.data) {
      state.meta = metaRes.data;
    }
    renderMetaBadges();

    const counts = (statusRes.data && statusRes.data.counts) || {};
    const totalCount = (statusRes.data && statusRes.data.total) || 0;

    function selectView(nextView, nextStatus) {
      storeJobsView(nextView);
      if (activeView !== nextView) {
        navigate(buildJobsURL(nextView, nextStatus, filterAgent, filterHost, filterQ));
      }
    }

    const viewToggle = el("div", { className: "view-toggle", role: "group", "aria-label": L("jobs.viewSwitchLabel") }, [
      el("button", {
        type: "button",
        className: "view-toggle-btn" + (activeView === "flat" ? " active" : ""),
        "aria-pressed": activeView === "flat" ? "true" : "false",
        text: L("jobs.viewFlat"),
        onClick: function () {
          selectView("flat", activeStatus === "all" ? "queued" : activeStatus);
        }
      }),
      el("button", {
        type: "button",
        className: "view-toggle-btn" + (activeView === "chain" ? " active" : ""),
        "aria-pressed": activeView === "chain" ? "true" : "false",
        text: L("jobs.viewChain"),
        onClick: function () {
          selectView("chain", "all");
        }
      })
    ]);

    const tabItems = [];
    if (activeView === "chain") {
      tabItems.push(
        el("button", {
          type: "button",
          className: "tab" + (activeStatus === "all" ? " active" : ""),
          onClick: function () {
            navigate(buildJobsURL("chain", "all", filterAgent, filterHost, filterQ));
          }
        }, [
          el("span", { text: L("common.all") }),
          el("span", { className: "tab-count", text: String(totalCount) })
        ])
      );
    }
    for (const st of ALL_STATUSES) {
      tabItems.push(
        el("button", {
          type: "button",
          className: "tab" + (st === activeStatus ? " active" : ""),
          onClick: function () {
            navigate(buildJobsURL(activeView, st, filterAgent, filterHost, filterQ));
          }
        }, [
          el("span", { text: () => jobStatusLabel(st) }),
          el("span", { className: "tab-count", text: String(counts[st] || 0) })
        ])
      );
    }
    const tabs = el("div", { className: "tabs" }, tabItems);

    const agentOpts = [el("option", { value: "", text: L("common.all") })];
    const agents = (state.meta && Array.isArray(state.meta.agents)) ? state.meta.agents : [];
    for (const a of agents) {
      agentOpts.push(el("option", { value: a, text: a, selected: a === filterAgent }));
    }
    if (filterAgent && !agents.includes(filterAgent)) {
      agentOpts.push(el("option", { value: filterAgent, text: filterAgent, selected: true }));
    }

    const hostOpts = [el("option", { value: "", text: L("common.all") })];
    const hosts = (state.meta && Array.isArray(state.meta.hosts)) ? state.meta.hosts : [];
    for (const h of hosts) {
      hostOpts.push(el("option", { value: h, text: h, selected: h === filterHost }));
    }
    if (filterHost && !hosts.includes(filterHost)) {
      hostOpts.push(el("option", { value: filterHost, text: filterHost, selected: true }));
    }

    const agentSelect = el("select", { name: "agent" }, agentOpts);
    const hostSelect = el("select", { name: "host" }, hostOpts);
    const qInput = el("input", {
      type: "text",
      name: "q",
      value: filterQ,
      placeholder: L("jobs.searchPlaceholder")
    });

    const filterForm = el("form", {
      className: "filter-bar",
      onSubmit: function (ev) {
        ev.preventDefault();
        navigate(buildJobsURL(activeView, activeStatus, agentSelect.value, hostSelect.value, qInput.value.trim()));
      }
    }, [
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("field.agent") }),
        agentSelect
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("field.host") }),
        hostSelect
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("jobs.searchLabel") }),
        qInput
      ]),
      el("div", { className: "btn-row" }, [
        el("button", { type: "submit", className: "btn btn-primary", text: L("common.filter") }),
        el("button", {
          type: "button",
          className: "btn btn-ghost",
          text: L("common.clear"),
          onClick: function () {
            navigate(buildJobsURL(activeView, activeStatus, "", "", ""));
          }
        })
      ])
    ]);

    const truncationNotice = (activeView === "chain" && truncatedStatuses.length > 0)
      ? el("div", {
          className: "alert alert-info small",
          text: () => t("jobs.chainTruncated", { statuses: truncatedStatuses.map(jobStatusLabel).join(", ") })
        })
      : null;

    let tableNode;
    if (activeView === "chain") {
      const fullForest = buildJobForest(loadedJobs);
      const visibleForest = activeStatus === "all"
        ? fullForest
        : fullForest.filter(function (rootNode) {
            return treeContainsStatus(rootNode, activeStatus);
          });
      tableNode = buildChainJobsTable(visibleForest, L("jobs.noMatchingChain"));
    } else {
      tableNode = buildJobsTable(loadedJobs, L("jobs.noMatch"));
    }

    const tableContainer = el("div", null, [tableNode]);
    const loadMoreContainer = el("div", { className: "load-more-row" });

    function updateLoadMore() {
      loadMoreContainer.replaceChildren();
      if (activeView !== "flat" || !hasMore || !nextCursor || !flatParams) {
        return;
      }
      const btn = el("button", {
        type: "button",
        className: "btn",
        text: L("jobs.loadMore"),
        onClick: async function () {
          btn.disabled = true;
          i18n.setText(btn, L("common.loading"));
          state.loadMoreSeq += 1;
          state.loadMoreButton = btn;
          try {
            const nextParams = new URLSearchParams(flatParams.toString());
            nextParams.set("cursor", String(nextCursor));
            const moreRes = await apiFetch("/jobs?" + nextParams.toString());
            // The list was redrawn while waiting: this page belongs to the old one.
            if (!btn.isConnected) {
              return;
            }
            if (!moreRes.ok) {
              showBanner("error", errorMessageFromResp(moreRes, "jobs.loadMoreFailed"));
              return;
            }
            const moreJobs = (moreRes.data && moreRes.data.jobs) || [];
            loadedJobs = loadedJobs.concat(moreJobs);
            nextCursor = moreRes.data ? moreRes.data.next_cursor : 0;
            hasMore = Boolean(moreRes.data && moreRes.data.has_more);
            state.flatPages += 1;
            tableContainer.replaceChildren(buildJobsTable(loadedJobs, L("jobs.noMatch")));
            updateLoadMore();
          } catch (err) {
            if (!err || err.status !== 401) {
              showBanner("error", errorAlert("jobs.loadMoreError", err));
            }
          } finally {
            if (state.loadMoreButton === btn) {
              state.loadMoreButton = null;
            }
          }
        }
      });
      loadMoreContainer.appendChild(btn);
    }
    updateLoadMore();

    const pageNodes = [
      el("div", { className: "page-header" }, [
        el("h1", { text: L("jobs.title") }),
        el("div", { className: "btn-row" }, [
          viewToggle,
          navLink("/ui/jobs/new", L("common.newJobButton"), "btn btn-primary")
        ])
      ]),
      tabs,
      filterForm
    ];
    if (truncationNotice) {
      pageNodes.push(truncationNotice);
    }
    pageNodes.push(tableContainer, loadMoreContainer);

    if (view && view.isStale()) {
      return;
    }
    if (!view) {
      state.flatPages = 1;
    }
    dom.app.replaceChildren.apply(dom.app, pageNodes);
  }

  function buildMiniChainSection(chainJobs, currentJobID, chainMeta) {
    const forest = buildJobForest(chainJobs);
    let primaryRoot = null;
    for (const rootNode of forest) {
      const flat = flattenChainTree(rootNode);
      if (flat.some(function (row) { return row.job.id === currentJobID; })) {
        primaryRoot = rootNode;
        break;
      }
    }
    if (!primaryRoot && forest.length > 0) {
      primaryRoot = forest[0];
    }

    if (!primaryRoot) {
      return el("section", { className: "section card" }, [
        el("h2", { className: "section-title", text: L("chain.sectionTitle") }),
        el("div", { className: "empty-state", text: L("chain.unavailable") })
      ]);
    }

    const summary = summarizeChainProgress(primaryRoot);
    const rendered = new Set();

    function renderTreeItem(node) {
      if (!node || !node.job || rendered.has(node.job.id)) {
        return null;
      }
      rendered.add(node.job.id);
      const j = node.job;
      const isCurrent = j.id === currentJobID;

      const linkAttrs = {
        href: "/ui/jobs/" + j.id,
        dataset: { nav: "true" },
        text: function () { return "#" + j.id + " " + (j.title || t("common.untitled")); }
      };
      if (isCurrent) {
        linkAttrs["aria-current"] = "page";
      }

      const nodeParts = [
        el("a", linkAttrs),
        ...jobStatusNodes(j)
      ];
      if (isCurrent) {
        nodeParts.push(el("span", { className: "mini-tree-current-tag", text: L("chain.currentTag") }));
      }
      if (node.isOrphanRoot && j.parent_id) {
        nodeParts.push(
          el("span", { className: "chain-orphan-note" }, [
            L("chain.orphanBefore"),
            navLink("/ui/jobs/" + j.parent_id, "#" + j.parent_id, "mono"),
            L("chain.orphanAfter")
          ])
        );
      }

      const itemChildren = [
        el("div", { className: "mini-tree-node" + (isCurrent ? " is-current" : "") }, nodeParts)
      ];

      if (Array.isArray(node.children) && node.children.length > 0) {
        const childLis = node.children.map(renderTreeItem).filter(Boolean);
        if (childLis.length > 0) {
          itemChildren.push(el("ul", { className: "mini-tree-children", role: "list" }, childLis));
        }
      }

      return el("li", { className: "mini-tree-item" }, itemChildren);
    }

    const rootLi = renderTreeItem(primaryRoot);

    const sectionChildren = [
      el("div", { className: "mini-tree-header" }, [
        el("h2", { className: "section-title", text: L("chain.sectionTitle") }),
        el("span", { className: "chain-summary", text: function () { return formatChainProgressSummary(summary); } })
      ])
    ];

    const fetchErrorNotice = function () { return formatChainFetchErrorNotice(chainMeta); };
    if (fetchErrorNotice()) {
      sectionChildren.push(
        el("div", { className: "alert alert-error small", role: "alert", text: fetchErrorNotice })
      );
    }

    const truncationNotice = function () { return formatChainTruncationNotice(chainMeta); };
    if (truncationNotice()) {
      sectionChildren.push(
        el("div", { className: "alert alert-info small", text: truncationNotice })
      );
    }

    sectionChildren.push(
      el("ul", { className: "mini-tree", role: "list" }, rootLi ? [rootLi] : [])
    );

    return el("section", { className: "section card" }, sectionChildren);
  }

  // ==================== 3. Job Detail (/ui/jobs/{id}) ====================
  function stopJobLog() {
    if (state.jobLogController) state.jobLogController.stop();
    state.jobLogController = null;
  }

  function buildJobLogPanel(job) {
    const path = "/jobs/" + job.id + "/log";
    const badge = el("span", { className: "badge" });
    const notices = el("div", { className: "log-meta" });
    const output = el("pre", { className: "log-viewer", role: "log",
      "aria-live": "off", "aria-label": L("detail.outputLog"), tabindex: "0" });
    let controller;
    let following = true;
    let hasStderr = false;
    function follow(value) {
      following = value;
      followButton.setAttribute("aria-pressed", String(value));
    }
    function scrollToTail() {
      output.scrollTop = output.scrollHeight;
    }
    const followButton = el("button", { type: "button", className: "btn",
      text: L("detail.logFollow"), "aria-pressed": "true", onClick() {
        follow(!following);
        if (following) scrollToTail();
      } });
    output.addEventListener("scroll", function () {
      follow(output.scrollHeight - output.scrollTop - output.clientHeight <= 24);
    });
    const stdout = el("button", { type: "button", className: "btn",
      text: L("detail.logStdout"), onClick() { controller.select("stdout"); } });
    const stderr = el("button", { type: "button", className: "btn",
      text: L("detail.logStderr"), onClick() { controller.select("stderr"); } });
    const streams = el("div", { role: "group", "aria-label": L("detail.logStream"), hidden: true }, [stdout, stderr]);
    const panel = el("section", { className: "section card job-log" }, [
      el("div", { className: "log-header" }, [
        el("h2", { className: "section-title", text: L("detail.outputLog") }),
        badge,
        el("div", { className: "log-controls" }, [
          streams, followButton,
          el("button", { type: "button", className: "btn", text: L("detail.logRefresh"),
            onClick() { void controller.refresh(); } })
        ])
      ]),
      notices,
      output
    ]);

    function render({ status, stream, data, failed, paused }) {
      const final = isFinalLogStatus(status);
      const available = data && data.available;
      const key = status === "claimed" ? (paused ? "logPaused" : "logLive")
        : final ? "logFinal" : available ? "logPrevious" : "";
      badge.hidden = !key;
      badge.classList.toggle("badge-live", key === "logLive");
      const labels = {
        logLive: L("detail.logLive"), logPaused: L("detail.logPaused"),
        logFinal: L("detail.logFinal"), logPrevious: L("detail.logPrevious")
      };
      i18n.setText(badge, labels[key] || "");
      if (data && stream === "stdout") hasStderr = data.has_stderr;
      streams.hidden = !hasStderr;
      stdout.setAttribute("aria-pressed", String(stream === "stdout"));
      stderr.setAttribute("aria-pressed", String(stream === "stderr"));

      const messages = [];
      if (data && data.truncated) {
        messages.push(L("detail.logTruncated", {
          tail: Math.ceil(Math.min(data.size_bytes, 65536) / 1024),
          size: Math.ceil(data.size_bytes / 1024)
        }));
      }
      if (data && data.source === "result_text") messages.push(L("detail.logResultFallback"));
      if (failed) messages.push(L("detail.logError"));
      notices.replaceChildren(...messages.map((message) => el("div", { text: message })));
      notices.hidden = messages.length === 0;

      if (available && data.content) {
        const content = stripLogANSI(data.content);
        const fallback = data.source === "result_text";
        const text = fallback
          ? () => describeResult(content, data.truncated ? stripLogANSI(job.result_text || "") : content)
          : content;
        if (output.textContent !== i18n.resolve(text) || output.dataset.empty) {
          delete output.dataset.empty;
          i18n.setText(output, text);
          if (following) scrollToTail();
        }
      } else {
        const empty = !data && !failed ? "logLoading" : status === "claimed" ? "logWaiting"
          : final || available ? "logEmpty" : "logNotStarted";
        if (output.dataset.empty !== empty) {
          output.dataset.empty = empty;
          const messages = {
            logLoading: L("detail.logLoading"), logWaiting: L("detail.logWaiting"),
            logEmpty: L("detail.logEmpty"), logNotStarted: L("detail.logNotStarted")
          };
          i18n.setText(output, messages[empty]);
        }
      }
    }

    return {
      panel,
      start() {
        controller = createJobLogController({
          status: job.status,
          visibility: document,
          async fetchLog(stream, signal) {
            const res = await apiFetch(path + "?stream=" + stream, { signal });
            if (!res.ok || !res.data || typeof res.data.job_status !== "string") {
              throw new Error("job log request failed");
            }
            return res.data;
          },
          render,
          onFinal() {
            void renderJobDetail(String(job.id), panel).then(finalJob => {
              // The last log poll may have arrived before the full result.
              if (finalJob && panel.isConnected) {
                job = finalJob;
                controller.paint();
              }
            }).catch((err) => {
              if (panel.isConnected && (!err || err.status !== 401)) {
                showBanner("error", errorAlert("detail.fetchFailed", err));
              }
            });
          }
        });
        state.jobLogController = controller;
      }
    };
  }

  async function fetchChainDetail(runID) {
    try {
      const result = await apiFetch("/chains/" + encodeURIComponent(runID));
      return result.ok ? result.data : null;
    } catch (_err) {
      return null;
    }
  }

  function chainRunLink(id, label) {
    return navLink("/ui/chains/" + encodeURIComponent(id), () => label() + " " + id, "mono");
  }

  function renderChainStatus(detail) {
    const run = detail && detail.run;
    const nodes = [el("h2", { className: "section-title", text: L("chain.state") })];
    if (!run || !run.outcome) {
      nodes.push(el("p", { text: L("chain.statusUnavailable") }));
      return el("section", { className: "card section" }, nodes);
    }

    const labels = {
      running: "chain.running", completed: "chain.completed",
      failed: "chain.failed", cancelled: "chain.cancelled"
    };
    const limit = detail.round_limit;
    if (run.outcome === "decision_required") {
      const label = run.decision === "pending" ? "chain.pending"
        : run.decision === "resumed" ? "chain.resumed" : "chain.unknown";
      nodes.push(el("p", { text: L(label) }));
      if (run.decision_resumed_run_id) {
        nodes.push(el("p", null, chainRunLink(run.decision_resumed_run_id, L("chain.successor"))));
      }
        const scan = detail.secret_scan;
        if (!limit && scan) {
          nodes.push(el("p", { text: L("chain.secretScan", {
            repo: scan.repo, pr: scan.pr, blocked: scan.blocked_total
          }) }));
          nodes.push(el("ul", null, (scan.findings || []).map((f) => el("li", {
            className: "mono",
            text: [f.rule, f.source, f.name + ":" + f.line + ":" + f.column, f.commit, f.fingerprint].filter(Boolean).join(" ")
          }))));
          const gaps = (scan.incomplete || []).filter((g) => !g.allowed);
          if (gaps.length) {
            nodes.push(el("h3", { text: L("chain.secretGaps") }),
              el("ul", null, gaps.map((g) => el("li", { className: "mono", text: g.kind + " scan-incomplete " + g.fingerprint }))));
          }
          nodes.push(el("p", null, el("code", { text: scan.show_command })));
          if (run.decision === "pending") {
            nodes.push(el("p", null, el("code", { text: scan.resume_command })), el("p", { text: scan.resume_guidance }));
          }
        }
      if (limit) {
        const noChange = limit.cause === "fix_no_change";
        const loop = limit.cause === "non_convergence" ? limit.convergence || {} : null;
        if (loop) {
          nodes.push(el("p", { text: L("chain.nonConvergence", { step: limit.step || "-", seq: limit.seq }) }));
          if (loop.rule === "unresolved_streak") {
            nodes.push(el("p", { text: L("chain.unresolvedStreak", {
              ids: (loop.finding_ids || []).join(", "), count: loop.observed, threshold: loop.threshold
            }) }));
            if (loop.findings) {
              nodes.push(el("ul", null, loop.findings.map((f) => el("li", { text: f.id + ": " + f.text }))));
            }
          } else if (loop.rule === "tree_repeat") {
            nodes.push(el("p", { text: L("chain.treeRepeat", {
              kind: loop.kind || "-", sha: loop.head_sha || "-", tree: loop.tree_sha || "-",
              commit: loop.match?.commit || "-"
            }) }));
          }
        } else {
          nodes.push(el("p", { text: noChange ? L("chain.fixNoChange", {
            round: limit.fix_round ?? "-", seq: limit.seq,
            sha: limit.fix_head_sha || "-", source: limit.fix_head_source || "-"
          }) : L("chain.limit", {
            step: limit.step || "-", seq: limit.seq, rounds: limit.rounds_completed ?? "-", max: limit.max_rounds
          }) }));
        }
        if (limit.job_id) {
          nodes.push(el("p", null, navLink("/ui/jobs/" + limit.job_id, L("common.jobLabel", { id: limit.job_id }), "mono")));
        }
        if ((noChange || loop) && limit.review_job_id) {
          nodes.push(el("p", null, navLink("/ui/jobs/" + limit.review_job_id, L("chain.reviewBasis", { id: limit.review_job_id }), "mono")));
        }
        nodes.push(el("p", { text: L("chain.verdict", {
          verdict: limit.final_verdict === "unknown" ? t("chain.unknown") : limit.final_verdict
        }) }));
        if (limit.artifact_sha256) {
          nodes.push(el("p", { text: "Artifact SHA-256 " + limit.artifact_sha256 }));
        }
        if (limit.reviewed_commit) {
          nodes.push(el("p", { text: L("chain.commit", { sha: limit.reviewed_commit }) }));
        }
        if (limit.findings_status === "reported" && Array.isArray(limit.unresolved_findings)) {
          nodes.push(el("h3", { text: L("chain.findings") }),
            el("ul", null, limit.unresolved_findings.map((finding) => el("li", { text: finding }))));
        } else {
          nodes.push(el("p", { text: L("chain.findingsUnknown") }));
        }
        if (limit.report_path) {
          nodes.push(el("p", { text: limit.report_path + " (SHA-256 " + limit.report_sha256 + ")" }));
        }
        nodes.push(el("p", null, el("code", { text: limit.show_command })));
        if (run.decision === "pending") {
          if (limit.resume_command) {
            nodes.push(el("p", null, el("code", { text: limit.resume_command })));
          }
          nodes.push(el("p", { text: limit.resume_guidance }));
        }
      }
    } else {
      nodes.push(el("p", { text: L(labels[run.outcome] || "chain.unknown") }));
      if (run.stop_reason || run.stop_detail) {
        nodes.push(el("p", {
          text: () => [run.stop_reason, describeFailure(run.stop_detail || "")].filter(Boolean).join(" — ")
        }));
      }
    }
    if (run.resumed_from_run_id) {
      nodes.push(el("p", null, chainRunLink(run.resumed_from_run_id, L("chain.source"))));
    }
    return el("section", { className: "card section" }, nodes);
  }

  const selectionCodeKeys = {
    explicit: "selection.explicit",
    default: "selection.default",
    default_insufficient_stats: "selection.defaultInsufficient",
    default_alternative_insufficient_stats: "selection.alternativeInsufficient",
    default_no_stats: "selection.noStats",
    default_usage_unavailable: "selection.usageUnavailable",
    default_all_blocked: "selection.allBlocked",
    pace_surplus: "selection.paceSurplus",
    default_unavailable: "selection.defaultUnavailable",
    next_healthy_insufficient_stats: "selection.nextHealthy",
    family_separation: "selection.familySeparation",
    follow: "selection.follow",
    follow_conflict: "selection.followConflict"
  };

  function renderModelSelection(detail) {
    const steps = detail?.model_selection?.steps || [];
    if (!steps.length) return [];
    const head = ["selection.step", "selection.model", "selection.reason"]
      .map((key) => el("th", { text: L(key) }));
    const rows = steps.map((s) => el("tr", null, [
      el("td", { className: "mono", text: s.step }),
      el("td", { className: "mono", text: s.agent + "/" + s.model + (s.effort ? " (" + s.effort + ")" : "") }),
      el("td", null, [
        el("div", { text: selectionCodeKeys[s.code] ? L(selectionCodeKeys[s.code]) : s.code }),
        el("details", null, [
          el("summary", { className: "muted small", text: L("selection.details") }),
          el("pre", { className: "mono small", text: s.reason || "" })
        ])
      ])
    ]));
    return [el("section", { className: "card section" }, [
      el("h2", { className: "section-title", text: L("selection.title") }),
      el("div", { className: "table-wrap" }, [
        el("table", null, [el("thead", null, [el("tr", null, head)]), el("tbody", null, rows)])
      ])
    ])];
  }

  async function renderChainDetail(runID) {
    const seq = state.renderSeq;
    setLoading(runID);
    const detail = await fetchChainDetail(runID);
    if (seq !== state.renderSeq || dom.app.hidden) return;
    const steps = detail?.steps || [];
    dom.app.replaceChildren(
      el("h1", { text: detail?.run?.title || runID }),
      renderChainStatus(detail),
      ...renderModelSelection(detail),
      detail?.pr_outcome ? prOutcomeLine(detail.pr_outcome) : el("span", { hidden: true }),
      el("ul", null, steps.filter((step) => step.job_id).map((step) =>
        el("li", null, navLink("/ui/jobs/" + step.job_id, step.step + " #" + step.job_id, "mono"))))
    );
  }

  async function renderJobDetail(rawID, existingLogPanel) {
    const seq = state.renderSeq;
    function stale() {
      return seq !== state.renderSeq || dom.app.hidden ||
        (existingLogPanel && !existingLogPanel.isConnected);
    }
    if (!existingLogPanel) stopJobLog();
    const jobID = Number(rawID);
    if (!Number.isInteger(jobID) || jobID <= 0) {
      dom.app.replaceChildren(
        el("div", { className: "alert alert-error", text: L("detail.invalidID", { id: rawID }) }),
        navLink("/ui/jobs", L("detail.backToJobs"), "btn")
      );
      return;
    }

    if (!existingLogPanel) setLoading(L("common.jobLabel", { id: jobID }));

    const [jobRes, metaRes] = await Promise.all([apiFetch("/jobs/" + jobID), apiFetch("/meta")]);
    if (stale()) return;
    if (metaRes.ok) state.meta = metaRes.data;
    if (!jobRes.ok) {
      throw i18nError(errorMessageFromResp(jobRes, "detail.fetchFailed", { id: jobID }));
    }
    const job = jobRes.data;

    const [decisionsRes, chainResult, runDetail] = await Promise.all([
      apiFetch("/gate/decisions?job_id=" + jobID + "&limit=50"),
      fetchFullJobChain(job, apiFetch),
      job.chain_run_id ? fetchChainDetail(job.chain_run_id) : null
    ]);
    if (stale()) return;
    const chainJobs = chainResult.jobs;

    const children = chainJobs
      .filter(function (cj) { return cj.parent_id === jobID; })
      .sort(function (a, b) { return a.id - b.id; });

    const decisions = (decisionsRes.ok && decisionsRes.data && decisionsRes.data.decisions) || [];

    function usageReasonText(code) {
      const map = {
        incomplete_measurement: "usage.reasonIncomplete",
        pool_mismatch: "usage.reasonPoolMismatch",
        account_unknown: "usage.reasonAccountUnknown",
        account_mismatch: "usage.reasonAccountMismatch",
        value_missing: "usage.reasonValueMissing",
        reset_at_unknown: "usage.reasonResetUnknown",
        reset_crossed: "usage.reasonResetCrossed",
        value_increased: "usage.reasonValueIncreased"
      };
      return map[code] ? t(map[code]) : (code || "-");
    }

    function formatPctOrDash(v) {
      return (v !== null && v !== undefined) ? (String(v) + "%") : "-";
    }

    function buildUsageMeasurementNode(m) {
      if (!m) {
        return "-";
      }
      const lines = [];
      if (m.status === "ok") {
        lines.push(el("div", {
          className: "mono",
          text: L("usage.measurementOk", {
            pool: m.pool || "-",
            weekly: formatPctOrDash(m.weekly_remaining_pct),
            short: formatPctOrDash(m.short_remaining_pct),
            at: formatTime(m.measured_at)
          })
        }));
        lines.push(el("div", {
          className: "muted small mono",
          text: L("usage.measurementMeta", {
            account: m.account_fp || "-",
            reset: m.reset_at ? formatTime(m.reset_at) : "-",
            shortReset: m.short_reset_at ? formatTime(m.short_reset_at) : "-",
            granularity: m.granularity || "-"
          })
        }));
      } else {
        lines.push(el("div", {
          className: "muted mono",
          text: L("usage.measurementFailed", {
            pool: m.pool || "-",
            status: m.status || "error",
            error: m.error || "-",
            at: formatTime(m.measured_at)
          })
        }));
        if (m.stderr) {
          lines.push(el("div", { className: "muted small mono", text: m.stderr }));
        }
      }
      return el("div", null, lines);
    }

    function buildUsageEndNode(curJob) {
      if (curJob.usage_end) {
        return buildUsageMeasurementNode(curJob.usage_end);
      }
      if (curJob.usage_start) {
        const key = curJob.status === "claimed" ? "usage.endPendingRunning" : "usage.endNone";
        return el("span", { className: "muted", text: L(key) });
      }
      return "-";
    }

    function buildUsageOverlapNode(o) {
      if (!o || !o.overlapped) {
        return null;
      }
      const parts = [el("span", { text: L("usage.overlapLabel") })];
      (o.job_ids || []).forEach(function (id, i) {
        parts.push(el("span", { text: i === 0 ? " " : ", " }));
        parts.push(navLink("/ui/jobs/" + id, "#" + id, "mono"));
      });
      const more = o.job_count - (o.job_ids || []).length;
      if (more > 0) {
        parts.push(el("span", { text: L("usage.overlapMore", { count: more }) }));
      }
      return el("div", { className: "alert alert-warn" }, parts);
    }

    function buildUsageDeltaNode(curJob) {
      const d = curJob.usage_delta;
      if (!d) {
        return "-";
      }
      const overlap = buildUsageOverlapNode(d.overlap);
      if (d.reason) {
        const reasonNode = el("span", {
          className: "muted",
          text: function () {
            return t("usage.deltaUnavailable", {
              reason: usageReasonText(d.reason),
              duration: String(d.duration_seconds)
            });
          }
        });
        return overlap ? el("div", null, [reasonNode, overlap]) : reasonNode;
      }
      const hasWeekly = d.weekly_used_pct !== null && d.weekly_used_pct !== undefined;
      const hasShort = d.short_used_pct !== null && d.short_used_pct !== undefined;
      const nodes = [
        el("div", {
          className: "mono",
          text: function () {
            const wText = hasWeekly
              ? (d.weekly_unchanged ? t("usage.unchanged") : String(d.weekly_used_pct) + "%")
              : t("usage.windowSkipped", { reason: usageReasonText(d.weekly_skip_reason) });
            const sText = hasShort
              ? (d.short_unchanged ? t("usage.unchanged") : String(d.short_used_pct) + "%")
              : t("usage.windowSkipped", { reason: usageReasonText(d.short_skip_reason) });
            return t("usage.deltaSummary", {
              weekly: wText,
              short: sText,
              duration: String(d.duration_seconds)
            });
          }
        })
      ];
      if (overlap) {
        nodes.push(overlap);
      }
      if (hasWeekly || hasShort) {
        nodes.push(el("div", { className: "muted small", text: L("usage.windowCaveat") }));
        if (d.granularity === "integer_percent") {
          nodes.push(el("div", { className: "muted small", text: L("usage.integerGranularityNote") }));
        }
      }
      return el("div", null, nodes);
    }

    function kv(label, valueNode) {
      const content = (valueNode instanceof Node)
        ? valueNode
        : el("span", { text: (valueNode !== undefined && valueNode !== null && valueNode !== "") ? String(valueNode) : "-" });
      return el("div", { className: "kv-item" }, [
        el("div", { className: "kv-key", text: label }),
        el("div", { className: "kv-val" }, [content])
      ]);
    }

    const parentNode = job.parent_id
      ? navLink("/ui/jobs/" + job.parent_id, L("common.jobLabel", { id: job.parent_id }), "mono")
      : "-";

    const wtText = job.worktree_spec
      ? [
          "repo_path=" + (job.worktree_spec.repo_path || ""),
          job.worktree_spec.base_ref ? ("base_ref=" + job.worktree_spec.base_ref) : "",
          job.worktree_spec.branch ? ("branch=" + job.worktree_spec.branch) : ""
        ].filter(Boolean).join(", ")
      : "-";

    const metaGrid = el("div", { className: "kv-grid" }, [
      kv(L("column.status"), el("div", null, jobStatusNodes(job))),
      kv(L("field.requestID"), el("span", { className: "mono", text: job.request_id || "-" })),
      kv(L("field.agent"), job.agent),
      kv(L("field.host"), job.host),
      kv(L("field.workdir"), el("span", { className: "mono", text: job.workdir || "-" })),
      kv(L("field.model"), job.model),
      kv(L("field.pool"), job.pool),
      job.project ? kv(L("field.project"), job.project) : null,
      job.priority ? kv(L("field.priority"), job.priority) : null,
      kv(L("field.altPools"), (Array.isArray(job.alt_pools) && job.alt_pools.length > 0) ? job.alt_pools.join(", ") : "-"),
      kv(L("column.parentJob"), parentNode),
      kv(L("field.selectionMode"), job.selection_mode || "-"),
      kv(L("field.selectedTarget"), job.selection_mode
        ? el("span", { className: "mono", text: [job.selected_agent, job.selected_model, job.selected_pool].map(function (v) { return v || "-"; }).join(" / ") })
        : "-"),
      kv(L("field.selectionReason"), job.selection_reason || "-"),
      kv(L("field.targetRef"), el("span", { className: "mono", text: job.target_ref || "-" })),
      kv(L("field.worktreeSpec"), el("span", { className: "mono", text: wtText })),
      kv(L("field.attempts"), String(job.attempts || 0)),
      kv(L("field.claimedBy"), el("span", { className: "mono", text: job.claimed_by || "-" })),
      kv(L("field.claimedAt"), el("span", { className: "mono", text: formatTime(job.claimed_at) })),
      kv(L("field.createdAt"), el("span", { className: "mono", text: formatTime(job.created_at) })),
      kv(L("field.updatedAt"), el("span", { className: "mono", text: formatTime(job.updated_at) })),
      kv(L("field.deliveredAt"), el("span", { className: "mono", text: formatTime(job.delivered_at) })),
      kv(L("field.sessionID"), el("span", { className: "mono", text: job.session_id || "-" })),
      kv(L("field.usageStart"), buildUsageMeasurementNode(job.usage_start)),
      kv(L("field.usageEnd"), buildUsageEndNode(job)),
      kv(L("field.usageDelta"), buildUsageDeltaNode(job))
    ]);

    // Allowed actions strictly per state:
    // - cancel: draft | queued | waiting (NEVER for claimed)
    // - requeue: failed | cancelled
    const actionNodes = [];
    if (CANCELLABLE_STATUSES.has(job.status)) {
      const reasonInput = el("input", {
        type: "text",
        placeholder: L("detail.cancelReasonPlaceholder")
      });
      const cancelBtn = el("button", {
        type: "button",
        className: "btn btn-danger",
        text: L("common.cancel"),
        onClick: async function () {
          if (!window.confirm(t("detail.cancelConfirm", { id: job.id }))) {
            return;
          }
          cancelBtn.disabled = true;
          try {
            const body = reasonInput.value.trim() ? { reason: reasonInput.value.trim() } : {};
            const res = await apiFetch("/jobs/" + job.id + "/cancel", {
              method: "POST",
              body: JSON.stringify(body)
            });
            if (!res.ok) {
              showBanner("error", errorMessageFromResp(res, "common.cancelFailed"));
              cancelBtn.disabled = false;
              return;
            }
            const cascaded = (res.data && Array.isArray(res.data.cancelled_child_ids)) ? res.data.cancelled_child_ids : [];
            showBanner("success", function () {
              const ids = cascaded.map(function (c) { return "#" + c; }).join(", ");
              const extra = cascaded.length > 0 ? t("detail.cascaded", { ids: ids }) : "";
              return t("detail.cancelled", { id: job.id, extra: extra });
            });
            await renderJobDetail(String(job.id));
          } catch (err) {
            if (!err || err.status !== 401) {
              showBanner("error", errorAlert("common.cancelError", err));
            }
          }
        }
      });
      actionNodes.push(
        el("div", { className: "input-row" }, [reasonInput, cancelBtn])
      );
    }

    if (REQUEUEABLE_STATUSES.has(job.status)) {
      const requeueBtn = el("button", {
        type: "button",
        className: "btn btn-primary",
        text: L("detail.requeue"),
        onClick: async function () {
          requeueBtn.disabled = true;
          try {
            const res = await apiFetch("/jobs/" + job.id + "/requeue", { method: "POST" });
            if (!res.ok) {
              showBanner("error", errorMessageFromResp(res, "detail.requeueFailed"));
              requeueBtn.disabled = false;
              return;
            }
            showBanner("success", L("detail.requeued", { id: job.id }));
            await renderJobDetail(String(job.id));
          } catch (err) {
            if (!err || err.status !== 401) {
              showBanner("error", errorAlert("detail.requeueError", err));
            }
          }
        }
      });
      actionNodes.push(requeueBtn);
    }

    const overviewCard = el("div", { className: "card section" }, [
      metaGrid,
      actionNodes.length > 0 ? el("div", { className: "actions-box" }, actionNodes) : null
    ]);

    const deliverySummary = (function () {
      if (job.status !== "done" && job.status !== "failed") {
        return el("div", { className: "card empty-state", text: L("detail.notDeliverable") });
      }
      const badge = job.delivered_at ? statusBadge("delivered") : statusBadge("undelivered");
      return el("div", { className: "card" }, [
        el("div", { className: "kv-grid" }, [
          kv(L("detail.deliveryState"), badge),
          kv(L("detail.deliveredAt"), el("span", { className: "mono", text: formatTime(job.delivered_at) })),
          kv(L("detail.jobState"), statusBadge(job.status))
        ])
      ]);
    })();

    const miniChainSection = buildMiniChainSection(chainJobs, job.id, chainResult);
    const directChildrenErrorNotice = formatDirectChildrenFetchErrorNotice(chainResult, job.id);
    const childrenSectionHeading = directChildrenErrorNotice
      ? L("detail.childrenPartial", { count: children.length })
      : L("detail.children", { count: children.length });
    const childrenEmptyText = directChildrenErrorNotice
      ? L("detail.noChildrenFetched")
      : L("detail.noChildren");
    const childrenSectionNodes = [
      el("h2", { className: "section-title", text: childrenSectionHeading })
    ];
    if (directChildrenErrorNotice) {
      childrenSectionNodes.push(
        el("div", {
          className: "alert alert-error small",
          role: "alert",
          text: function () { return formatDirectChildrenFetchErrorNotice(chainResult, job.id); }
        })
      );
    }
    childrenSectionNodes.push(buildJobsTable(children, childrenEmptyText));

    const jobLog = existingLogPanel ? null : buildJobLogPanel(job);
    const beforeLog = [
      el("div", { className: "page-header" }, [
        el("h1", {
          text: function () {
            return t("detail.heading", { id: job.id, title: job.title || t("common.untitled") });
          }
        }),
        el("div", { className: "btn-row" }, [
          navLink("/ui/jobs?view=chain", L("detail.chainList"), "btn"),
          navLink("/ui/jobs?status=" + encodeURIComponent(job.status), L("detail.backToList"), "btn")
        ])
      ]),
      overviewCard,
      job.chain_run_id ? renderChainStatus(runDetail) : null,
      miniChainSection
    ].filter(Boolean);
    const afterLog = [
      el("section", { className: "section card" }, [
        el("h2", { className: "section-title", text: L("detail.instructions") }),
        el("pre", { text: job.instructions || L("common.emptyText") })
      ]),
      el("section", { className: "section card" }, [
        el("h2", { className: "section-title", text: L("detail.acceptance") }),
        el("pre", { text: () => describeCriteria(job.acceptance_criteria || "") || t("common.emptyText") })
      ]),
      el("section", { className: "section card" }, [
        el("h2", { className: "section-title", text: L("detail.result") }),
        el("pre", { text: () => describeResult(job.result_text || "") || t("common.emptyText") })
      ]),
      el("section", { className: "section card" }, [
        el("h2", { className: "section-title", text: L("detail.lastError") }),
        el("pre", { text: () => describeFailure(job.last_error || "", job.acceptance_criteria || "") || t("common.emptyText") })
      ]),
      el("section", { className: "section" }, childrenSectionNodes),
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("detail.gateHistory", { count: decisions.length }) }),
        buildGateDecisionsTable(decisions)
      ]),
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("detail.deliveryRecord") }),
        deliverySummary
      ])
    ];
    if (existingLogPanel) {
      // Keep the output node mounted so final metadata cannot disturb scroll or selection.
      for (const node of Array.from(dom.app.childNodes)) {
        if (node !== existingLogPanel) node.remove();
      }
      existingLogPanel.before(...beforeLog);
      existingLogPanel.after(...afterLog);
      return job;
    } else {
      dom.app.replaceChildren(...beforeLog, jobLog.panel, ...afterLog);
      jobLog.start();
    }
  }

  // ==================== 4. New Job Form (/ui/jobs/new) ====================
  async function renderNewJobForm() {
    setLoading(L("newJob.title"));

    const parentStatuses = ["queued", "claimed", "waiting", "draft", "done"];
    const [metaRes, ...parentResults] = await Promise.all([
      apiFetch("/meta"),
      ...parentStatuses.map(function (st) {
        return apiFetch("/jobs?status=" + encodeURIComponent(st) + "&desc=true&limit=25");
      })
    ]);

    if (!metaRes.ok) {
      throw i18nError(errorMessageFromResp(metaRes, "newJob.metaFetchFailed"));
    }
    state.meta = metaRes.data;
    renderMetaBadges();

    const parentCandidates = [];
    const seenParentIDs = new Set();
    for (const pr of parentResults) {
      if (pr.ok && pr.data && Array.isArray(pr.data.jobs)) {
        for (const j of pr.data.jobs) {
          if (!seenParentIDs.has(j.id)) {
            seenParentIDs.add(j.id);
            parentCandidates.push(j);
          }
        }
      }
    }
    parentCandidates.sort(function (a, b) {
      return b.id - a.id;
    });

    const agents = Array.isArray(state.meta.agents) ? state.meta.agents : [];
    const pools = Array.isArray(state.meta.pools) ? state.meta.pools : [];

    const requestIDInput = el("input", {
      type: "text",
      name: "request_id",
      value: generateRequestID(),
      required: true
    });
    const regenBtn = el("button", {
      type: "button",
      className: "btn btn-sm",
      text: L("newJob.regenerate"),
      onClick: function () {
        requestIDInput.value = generateRequestID();
      }
    });

    const titleInput = el("input", {
      type: "text",
      name: "title",
      placeholder: L("newJob.titlePlaceholder"),
      required: true
    });

    const agentSelect = el("select", { name: "agent" }, [
      el("option", { value: "", text: L("common.selectOption") }),
      ...agents.map(function (a, idx) {
        return el("option", { value: a, text: a, selected: idx === 0 });
      })
    ]);

    const hostSelect = el("select", { name: "host" });
    const hostNotice = el("div", {
      className: "host-empty-notice small",
      "aria-live": "polite",
      hidden: true
    });

    const workdirInput = el("input", {
      type: "text",
      name: "workdir",
      placeholder: "/path/to/workdir"
    });

    const modelSelect = el("select", { name: "model_select", hidden: true });
    const modelInput = el("input", {
      type: "text",
      name: "model",
      placeholder: L("newJob.modelPlaceholder")
    });
    const modelControlWrap = el("div", { className: "model-control" }, [modelSelect, modelInput]);

    const poolDisplay = el("div", {
      id: "derived-pool-display",
      className: "derived-pool-display mono",
      "aria-live": "polite"
    });

    function getSelectedModelValue() {
      if (!modelSelect.hidden) {
        return modelSelect.value.trim();
      }
      return modelInput.value.trim();
    }

    function updateDerivedPoolDisplay() {
      const derived = derivePoolForSelection(state.meta, agentSelect.value, getSelectedModelValue());
      i18n.setText(poolDisplay, function () { return formatDerivedPoolLabel(derived); });
    }

    function updateModelControl() {
      const catalog = getModelsForHostAgent(state.meta, hostSelect.value, agentSelect.value);
      const prevVal = getSelectedModelValue();
      if (catalog.length > 0) {
        const opts = [el("option", { value: "", text: L("newJob.modelDefault") })];
        let matchedPrev = false;
        for (const m of catalog) {
          const isSelected = prevVal !== "" && m.id === prevVal;
          if (isSelected) {
            matchedPrev = true;
          }
          opts.push(el("option", {
            value: m.id,
            text: formatModelOptionLabel(m),
            selected: isSelected
          }));
        }
        modelSelect.replaceChildren(...opts);
        if (!matchedPrev && catalog.length > 0) {
          modelSelect.value = catalog[0].id;
        }
        modelSelect.hidden = false;
        modelInput.hidden = true;
      } else {
        modelSelect.replaceChildren();
        modelSelect.hidden = true;
        modelInput.hidden = false;
      }
      updateDerivedPoolDisplay();
    }

    function updateHostOptions() {
      const selectedAgent = agentSelect.value;
      const filteredHosts = getHostsForAgent(state.meta, selectedAgent);
      const notice = formatNoMatchingHostNotice(selectedAgent, filteredHosts);
      const prevHost = hostSelect.value;
      if (notice) {
        hostSelect.replaceChildren(el("option", { value: "", text: L("newJob.noHostOption") }));
        hostSelect.value = "";
        hostSelect.disabled = true;
        i18n.setText(hostNotice, function () {
          return formatNoMatchingHostNotice(selectedAgent, filteredHosts);
        });
        hostNotice.hidden = false;
      } else {
        const opts = [el("option", { value: "", text: L("common.selectOption") })];
        let hasPrev = false;
        for (let i = 0; i < filteredHosts.length; i += 1) {
          const h = filteredHosts[i];
          if (h === prevHost) {
            hasPrev = true;
          }
          opts.push(el("option", { value: h, text: h }));
        }
        hostSelect.replaceChildren(...opts);
        hostSelect.disabled = false;
        if (hasPrev) {
          hostSelect.value = prevHost;
        } else if (filteredHosts.length > 0) {
          hostSelect.value = filteredHosts[0];
        } else {
          hostSelect.value = "";
        }
        i18n.setText(hostNotice, "");
        hostNotice.hidden = true;
      }
      updateModelControl();
    }

    agentSelect.addEventListener("change", updateHostOptions);
    hostSelect.addEventListener("change", updateModelControl);
    modelSelect.addEventListener("change", updateDerivedPoolDisplay);
    modelInput.addEventListener("input", updateDerivedPoolDisplay);
    updateHostOptions();

    const altPoolCheckboxes = [];
    const altPoolsGroup = el("div", { className: "checkbox-group" },
      pools.length > 0
        ? pools.map(function (p) {
            const cb = el("input", { type: "checkbox", value: p });
            altPoolCheckboxes.push(cb);
            return el("label", { className: "field-inline" }, [cb, el("span", { text: p })]);
          })
        : [el("span", { className: "muted small", text: L("newJob.noPools") })]
    );

    const parentSelect = el("select", { name: "parent_id" }, [
      el("option", { value: "", text: L("common.noneOption") }),
      ...parentCandidates.map(function (j) {
        return el("option", {
          value: String(j.id),
          text: function () {
            return "#" + j.id + " [" + jobStatusLabel(j.status) + "] " + (j.title || t("common.untitled"));
          }
        });
      })
    ]);

    const draftCheckbox = el("input", { type: "checkbox", name: "draft" });

    const instructionsInput = el("textarea", {
      name: "instructions",
      placeholder: L("newJob.instructionsPlaceholder")
    });

    const acceptanceInput = el("textarea", {
      name: "acceptance_criteria",
      placeholder: L("newJob.acceptancePlaceholder")
    });

    const targetRefInput = el("input", {
      type: "text",
      name: "target_ref",
      placeholder: L("newJob.targetRefPlaceholder")
    });
    const repoPathInput = el("input", {
      type: "text",
      name: "wt_repo_path",
      placeholder: "/path/to/git/repo"
    });
    const baseRefInput = el("input", {
      type: "text",
      name: "wt_base_ref",
      placeholder: "main"
    });
    const branchInput = el("input", {
      type: "text",
      name: "wt_branch",
      placeholder: "feat/my-branch"
    });

    const resultArea = el("div", { className: "section" });
    const submitBtn = el("button", { type: "submit", className: "btn btn-primary", text: L("newJob.submit") });

    const form = el("form", {
      className: "card form-stack",
      onSubmit: async function (ev) {
        ev.preventDefault();
        resultArea.replaceChildren();

        const reqID = requestIDInput.value.trim();
        const title = titleInput.value.trim();
        if (!reqID || !title) {
          resultArea.replaceChildren(
            el("div", { className: "alert alert-error", text: L("newJob.required") })
          );
          return;
        }

        const payload = {
          request_id: reqID,
          title: title,
          draft: Boolean(draftCheckbox.checked),
          agent: agentSelect.value,
          host: hostSelect.value,
          workdir: workdirInput.value.trim(),
          model: getSelectedModelValue(),
          instructions: instructionsInput.value,
          acceptance_criteria: acceptanceInput.value
        };

        const altPools = altPoolCheckboxes
          .filter(function (cb) { return cb.checked; })
          .map(function (cb) { return cb.value; });
        if (altPools.length > 0) {
          payload.alt_pools = altPools;
        }

        if (parentSelect.value) {
          const pid = Number(parentSelect.value);
          if (Number.isInteger(pid) && pid > 0) {
            payload.parent_id = pid;
          }
        }

        const targetRef = targetRefInput.value.trim();
        if (targetRef) {
          payload.target_ref = targetRef;
        }

        const repoPath = repoPathInput.value.trim();
        const baseRef = baseRefInput.value.trim();
        const branch = branchInput.value.trim();
        if (repoPath || baseRef || branch) {
          payload.worktree_spec = {
            repo_path: repoPath,
            base_ref: baseRef,
            branch: branch
          };
        }

        submitBtn.disabled = true;
        i18n.setText(submitBtn, L("newJob.submitting"));
        try {
          const res = await apiFetch("/jobs", {
            method: "POST",
            body: JSON.stringify(payload)
          });

          if (res.status === 202) {
            const held = (res.data && res.data.held) || {};
            const heldID = (res.data && res.data.held_id) || held.id || "-";
            const reason = held.reason || L("newJob.heldDefaultReason");
            const snap = held.snapshot_summary || "";
            resultArea.replaceChildren(
              el("div", { className: "alert alert-warn" }, [
                el("strong", { text: L("newJob.heldHeading") }),
                el("div", { className: "mono", text: "held_id: " + heldID }),
                el("div", {
                  text: function () { return t("newJob.heldReason", { reason: i18n.resolve(reason) }); }
                }),
                workspaceConflictNode(held.workspace_conflict),
                snap ? el("div", { className: "small muted", text: L("newJob.heldSnapshot", { snapshot: snap }) }) : null,
                el("div", { className: "btn-row" }, [
                  navLink("/ui/gate/held", L("newJob.checkHeld"), "btn btn-sm")
                ])
              ])
            );
          } else if (res.status === 201 || res.status === 200) {
            const job = res.data && res.data.job;
            const created = Boolean(res.data && res.data.created);
            const heading = created
              ? L("newJob.created")
              : L("newJob.existing");
            resultArea.replaceChildren(
              el("div", { className: "alert alert-success" }, [
                el("strong", { text: heading }),
                job
                  ? el("div", { text: () => t("newJob.createdSummary", {
                    id: job.id, title: job.title, status: jobStatusLabel(job.status)
                  }) })
                  : null,
                job ? workspaceConflictNode(job.workspace_conflict) : null,
                job
                  ? el("div", { className: "btn-row" }, [
                      navLink("/ui/jobs/" + job.id, L("newJob.openDetail", { id: job.id }), "btn btn-primary btn-sm"),
                      el("button", {
                        type: "button",
                        className: "btn btn-sm",
                        text: L("newJob.again"),
                        onClick: function () {
                          requestIDInput.value = generateRequestID();
                          resultArea.replaceChildren();
                        }
                      })
                    ])
                  : null
              ])
            );
          } else {
            resultArea.replaceChildren(
              el("div", { className: "alert alert-error", text: errorMessageFromResp(res, "newJob.failed") })
            );
          }
        } catch (err) {
          if (!err || err.status !== 401) {
            resultArea.replaceChildren(
              el("div", { className: "alert alert-error", text: errorAlert("newJob.submitError", err) })
            );
          }
        } finally {
          submitBtn.disabled = false;
          i18n.setText(submitBtn, L("newJob.submit"));
        }
      }
    }, [
      el("div", { className: "field" }, [
        el("span", { className: "field-label", text: L("newJob.requestIDLabel") }),
        el("div", { className: "input-row" }, [requestIDInput, regenBtn])
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("newJob.titleLabel") }),
        titleInput
      ]),
      el("div", { className: "form-grid" }, [
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("field.agent") }),
          agentSelect
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("field.host") }),
          hostSelect,
          hostNotice
        ]),
        el("div", { className: "field" }, [
          el("span", { className: "field-label", text: L("field.model") }),
          modelControlWrap
        ]),
        el("div", { className: "field" }, [
          el("span", { className: "field-label", text: L("newJob.poolLabel") }),
          poolDisplay
        ])
      ]),
      el("div", { className: "form-grid" }, [
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("field.workdir") }),
          workdirInput
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("newJob.parentLabel") }),
          parentSelect
        ])
      ]),
      el("div", { className: "field" }, [
        el("span", { className: "field-label", text: L("newJob.altPoolsLabel") }),
        altPoolsGroup
      ]),
      el("label", { className: "field-inline" }, [
        draftCheckbox,
        el("span", { text: L("newJob.draftLabel") })
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("detail.instructions") }),
        instructionsInput
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("detail.acceptance") }),
        acceptanceInput
      ]),
      el("details", { className: "advanced-box" }, [
        el("summary", { text: L("newJob.advanced") }),
        el("div", { className: "form-stack" }, [
          el("label", { className: "field" }, [
            el("span", { className: "field-label", text: "target_ref" }),
            targetRefInput
          ]),
          el("div", { className: "form-grid" }, [
            el("label", { className: "field" }, [
              el("span", { className: "field-label", text: "worktree_spec.repo_path" }),
              repoPathInput
            ]),
            el("label", { className: "field" }, [
              el("span", { className: "field-label", text: "worktree_spec.base_ref" }),
              baseRefInput
            ]),
            el("label", { className: "field" }, [
              el("span", { className: "field-label", text: "worktree_spec.branch" }),
              branchInput
            ])
          ])
        ])
      ]),
      el("div", { className: "btn-row" }, [
        submitBtn,
        navLink("/ui/jobs", L("common.cancel"), "btn btn-ghost")
      ])
    ]);

    dom.app.replaceChildren(
      el("div", { className: "page-header" }, [
        el("h1", { text: L("newJob.title") })
      ]),
      resultArea,
      form
    );
  }

  // ==================== 5. Held Jobs (/ui/gate/held) ====================
  async function renderHeldJobs(searchParams) {
    const validStatuses = ["held", "released", "cancelled", "all"];
    const reqStatus = (searchParams && searchParams.get("status")) || "held";
    const activeStatus = validStatuses.includes(reqStatus) ? reqStatus : "held";

    setLoading(L("held.title"));
    const res = await apiFetch("/gate/held?status=" + encodeURIComponent(activeStatus) + "&limit=100");
    if (!res.ok) {
      throw i18nError(errorMessageFromResp(res, "held.fetchFailed"));
    }
    const items = (res.data && res.data.held) || [];

    const tabs = el("div", { className: "tabs" }, validStatuses.map(function (st) {
      return el("button", {
        type: "button",
        className: "tab" + (st === activeStatus ? " active" : ""),
        text: st,
        onClick: function () {
          navigate("/ui/gate/held?status=" + encodeURIComponent(st));
        }
      });
    }));

    const outcomeArea = el("div", { className: "section" });

    let contentNode;
    if (items.length === 0) {
      contentNode = el("div", { className: "card empty-state", text: L("held.noMatch") });
    } else {
      const rows = items.map(function (h) {
        const title = (h.payload && h.payload.title) ? h.payload.title : L("common.noTitle");
        const agentHost = ((h.payload && h.payload.agent) || "-") + " / " + ((h.payload && h.payload.host) || "-");
        const poolsText = (h.pool || "-") + (Array.isArray(h.alt_pools) && h.alt_pools.length > 0 ? " (alt: " + h.alt_pools.join(", ") + ")" : "");

        const actionCellChildren = [];
        if (h.status === "held") {
          const releaseBtn = el("button", {
            type: "button",
            className: "btn btn-primary btn-sm",
            text: L("held.release"),
            onClick: async function () {
              releaseBtn.disabled = true;
              i18n.setText(releaseBtn, L("held.releasing"));
              try {
                const relRes = await apiFetch("/gate/held/" + encodeURIComponent(h.id) + "/release", {
                  method: "POST"
                });
                if (relRes.status === 200 && relRes.data && relRes.data.released) {
                  const jid = relRes.data.job_id;
                  showBanner(
                    "success",
                    L("held.released", { id: h.id, jobID: jid }),
                    navLink("/ui/jobs/" + jid, L("common.openJob", { id: jid }), "btn btn-sm")
                  );
                  await renderHeldJobs(searchParams);
                } else if (relRes.status === 409) {
                  const reason = (relRes.data && (relRes.data.reason || relRes.data.error)) || L("held.skippedDefaultReason");
                  outcomeArea.replaceChildren(
                    el("div", {
                      className: "alert alert-warn",
                      text: function () { return t("held.skipped", { id: h.id, reason: i18n.resolve(reason) }); }
                    })
                  );
                  releaseBtn.disabled = false;
                  i18n.setText(releaseBtn, L("held.release"));
                } else {
                  outcomeArea.replaceChildren(
                    el("div", { className: "alert alert-error", text: errorMessageFromResp(relRes, "held.releaseFailed") })
                  );
                  releaseBtn.disabled = false;
                  i18n.setText(releaseBtn, L("held.release"));
                }
              } catch (err) {
                if (!err || err.status !== 401) {
                  outcomeArea.replaceChildren(
                    el("div", { className: "alert alert-error", text: errorAlert("held.releaseError", err) })
                  );
                  releaseBtn.disabled = false;
                  i18n.setText(releaseBtn, L("held.release"));
                }
              }
            }
          });

          const cancelBtn = el("button", {
            type: "button",
            className: "btn btn-danger btn-sm",
            text: L("common.cancel"),
            onClick: async function () {
              if (!window.confirm(t("held.cancelConfirm", { id: h.id }))) {
                return;
              }
              cancelBtn.disabled = true;
              try {
                const delRes = await apiFetch("/gate/held/" + encodeURIComponent(h.id), {
                  method: "DELETE"
                });
                if (!delRes.ok) {
                  outcomeArea.replaceChildren(
                    el("div", { className: "alert alert-error", text: errorMessageFromResp(delRes, "common.cancelFailed") })
                  );
                  cancelBtn.disabled = false;
                  return;
                }
                showBanner("success", L("held.cancelled", { id: h.id }));
                await renderHeldJobs(searchParams);
              } catch (err) {
                if (!err || err.status !== 401) {
                  outcomeArea.replaceChildren(
                    el("div", { className: "alert alert-error", text: errorAlert("common.cancelError", err) })
                  );
                  cancelBtn.disabled = false;
                }
              }
            }
          });

          actionCellChildren.push(el("div", { className: "btn-row" }, [releaseBtn, cancelBtn]));
        } else if (h.released_job_id) {
          actionCellChildren.push(navLink("/ui/jobs/" + h.released_job_id, L("common.jobLabel", { id: h.released_job_id }), "mono"));
        } else {
          actionCellChildren.push(el("span", { className: "muted", text: "-" }));
        }

        return el("tr", null, [
          el("td", { className: "mono", text: h.id }),
          el("td", null, [statusBadge(h.status)]),
          el("td", null, [
            el("div", { text: title }),
            el("div", { className: "small muted mono", text: agentHost }),
            schedulingText(h.payload) ? el("div", { className: "small muted mono", text: schedulingText(h.payload) }) : null
          ].concat(heldContextNodes(h))),
          el("td", { className: "mono small", text: poolsText }),
          el("td", null, [
            el("div", { text: h.reason || "-" }),
            workspaceConflictNode(h.workspace_conflict)
          ]),
          el("td", { className: "mono small", text: h.snapshot_summary || "-" }),
          heldTimeCell(h),
          el("td", null, actionCellChildren)
        ]);
      });

      contentNode = el("div", { className: "table-wrap" }, [
        el("table", null, [
          el("thead", null, [
            el("tr", null, [
              el("th", { text: L("field.heldID") }),
              el("th", { text: L("column.status") }),
              el("th", { text: L("held.titleAgentHost") }),
              el("th", { text: L("column.pool") }),
              el("th", { text: L("column.holdReason") }),
              el("th", { text: L("held.snapshot") }),
              el("th", { text: L("column.createdAt") }),
              el("th", { text: L("held.actions") })
            ])
          ]),
          el("tbody", null, rows)
        ])
      ]);
    }

    dom.app.replaceChildren(
      el("div", { className: "page-header" }, [
        el("h1", { text: L("held.title") })
      ]),
      tabs,
      outcomeArea,
      contentNode
    );
  }

  // ==================== 6. Gate Decisions (/ui/gate/decisions) ====================
  async function renderGateDecisions(searchParams) {
    const jobIDFilter = (searchParams && searchParams.get("job_id")) || "";
    const heldIDFilter = (searchParams && searchParams.get("held_id")) || "";

    setLoading(L("decisions.title"));
    const params = new URLSearchParams();
    params.set("limit", "100");
    if (jobIDFilter) params.set("job_id", jobIDFilter);
    if (heldIDFilter) params.set("held_id", heldIDFilter);

    const res = await apiFetch("/gate/decisions?" + params.toString());
    if (!res.ok) {
      throw i18nError(errorMessageFromResp(res, "decisions.fetchFailed"));
    }
    const decisions = (res.data && res.data.decisions) || [];

    const jobInput = el("input", { type: "number", name: "job_id", value: jobIDFilter, placeholder: L("decisions.jobIDPlaceholder"), min: "1" });
    const heldInput = el("input", { type: "text", name: "held_id", value: heldIDFilter, placeholder: "held_id" });

    const filterForm = el("form", {
      className: "filter-bar",
      onSubmit: function (ev) {
        ev.preventDefault();
        const sp = new URLSearchParams();
        if (jobInput.value.trim()) sp.set("job_id", jobInput.value.trim());
        if (heldInput.value.trim()) sp.set("held_id", heldInput.value.trim());
        const qs = sp.toString();
        navigate("/ui/gate/decisions" + (qs ? "?" + qs : ""));
      }
    }, [
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("field.jobID") }),
        jobInput
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("field.heldID") }),
        heldInput
      ]),
      el("div", { className: "btn-row" }, [
        el("button", { type: "submit", className: "btn btn-primary", text: L("common.filter") }),
        el("button", {
          type: "button",
          className: "btn btn-ghost",
          text: L("common.clear"),
          onClick: function () {
            navigate("/ui/gate/decisions");
          }
        })
      ])
    ]);

    dom.app.replaceChildren(
      el("div", { className: "page-header" }, [
        el("h1", { text: L("decisions.title") })
      ]),
      filterForm,
      buildGateDecisionsTable(decisions)
    );
  }

  function buildGateDecisionsTable(decisions) {
    if (!decisions || decisions.length === 0) {
      return el("div", { className: "card empty-state", text: L("decisions.empty") });
    }
    const rows = decisions.map(function (d) {
      let targetNode;
      if (d.job_id) {
        targetNode = navLink("/ui/jobs/" + d.job_id, L("decisions.targetJob", { id: d.job_id }), "mono");
      } else if (d.held_id) {
        targetNode = navLink("/ui/gate/held", L("decisions.targetHeld", { id: d.held_id }), "mono");
      } else {
        targetNode = el("span", { className: "muted", text: "-" });
      }
      return el("tr", null, [
        el("td", { className: "mono", text: String(d.id) }),
        el("td", null, [statusBadge(d.decision)]),
        el("td", { text: d.mode || "-" }),
        el("td", null, [targetNode]),
        el("td", { className: "mono small", text: d.requested_pool || "-" }),
        el("td", { className: "mono small", text: d.selected_pool || "-" }),
        el("td", { className: "small", text: d.blocked_by || (d.bypassed ? "bypassed" : "-") }),
        el("td", { className: "small", text: d.reason || "-" }),
        el("td", { className: "mono small muted", text: formatTime(d.measured_at) }),
        el("td", { className: "mono small muted", text: formatTime(d.decided_at) })
      ]);
    });
    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [
          el("tr", null, [
            el("th", { text: L("field.id") }),
            el("th", { text: L("decisions.decision") }),
            el("th", { text: L("decisions.mode") }),
            el("th", { text: L("decisions.target") }),
            el("th", { text: L("decisions.requestedPool") }),
            el("th", { text: L("decisions.selectedPool") }),
            el("th", { text: L("decisions.blockedBy") }),
            el("th", { text: L("decisions.reason") }),
            el("th", { text: L("decisions.measuredAt") }),
            el("th", { text: L("decisions.decidedAt") })
          ])
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  // ==================== 7. Deliveries (/ui/deliveries) ====================
  async function renderDeliveries(searchParams, view) {
    const validStatuses = [
      { key: "undelivered", label: L("deliveries.undelivered") },
      { key: "delivered", label: L("deliveries.delivered") },
      { key: "all", label: L("common.all") }
    ];
    const reqStatus = (searchParams && searchParams.get("status")) || "undelivered";
    const activeStatus = validStatuses.some(function (s) { return s.key === reqStatus; }) ? reqStatus : "undelivered";

    if (!view) {
      setLoading(L("deliveries.title"));
    }
    const res = await apiFetch("/deliveries?status=" + encodeURIComponent(activeStatus) + "&limit=100");
    if (!res.ok) {
      throw i18nError(errorMessageFromResp(res, "deliveries.fetchFailed"));
    }
    const jobs = (res.data && res.data.jobs) || [];

    const tabs = el("div", { className: "tabs" }, validStatuses.map(function (st) {
      return el("button", {
        type: "button",
        className: "tab" + (st.key === activeStatus ? " active" : ""),
        text: st.label,
        onClick: function () {
          navigate("/ui/deliveries?status=" + encodeURIComponent(st.key));
        }
      });
    }));

    if (view && view.isStale()) {
      return;
    }
    dom.app.replaceChildren(
      el("div", { className: "page-header" }, [
        el("h1", { text: L("deliveries.title") })
      ]),
      tabs,
      buildDeliveriesTable(jobs, function () {
        state.renderSeq += 1;
        void renderDeliveries(searchParams);
      })
    );
  }

  function buildDeliveriesTable(jobs, onDelivered) {
    if (!jobs || jobs.length === 0) {
      return el("div", { className: "card empty-state", text: L("deliveries.empty") });
    }
    const rows = jobs.map(function (j) {
      const deliveredBadge = j.delivered_at ? statusBadge("delivered") : statusBadge("undelivered");
      const previewText = () => j.status === "failed"
        ? describeFailure(j.last_error || "", j.acceptance_criteria || "") || "-"
        : describeResult(j.result_text || "") || "-";
      const actionNodes = [];
      if (!j.delivered_at && typeof onDelivered === "function") {
        const markBtn = el("button", {
          type: "button",
          className: "btn btn-sm",
          text: L("deliveries.mark"),
          onClick: async function () {
            markBtn.disabled = true;
            try {
              const res = await apiFetch("/jobs/" + j.id + "/deliver", { method: "POST" });
              if (!res.ok) {
                showBanner("error", errorMessageFromResp(res, "deliveries.markFailed"));
                markBtn.disabled = false;
                return;
              }
              showBanner("success", L("deliveries.marked", { id: j.id }));
              onDelivered();
            } catch (err) {
              if (!err || err.status !== 401) {
                showBanner("error", errorAlert("deliveries.markError", err));
                markBtn.disabled = false;
              }
            }
          }
        });
        actionNodes.push(markBtn);
      } else {
        actionNodes.push(el("span", { className: "mono small muted", text: formatTime(j.delivered_at) }));
      }

      return el("tr", null, [
        el("td", { className: "mono" }, [navLink("/ui/jobs/" + j.id, "#" + j.id)]),
        el("td", null, [navLink("/ui/jobs/" + j.id, j.title || L("common.untitled"))]),
        el("td", null, [statusBadge(j.status)]),
        el("td", null, [deliveredBadge]),
        el("td", { className: "mono small", text: (j.agent || "-") + " / " + (j.host || "-") }),
        el("td", { className: "preview-cell small", text: previewText }),
        el("td", { className: "mono small muted", text: formatTime(j.updated_at) }),
        el("td", null, actionNodes)
      ]);
    });

    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [
          el("tr", null, [
            el("th", { text: L("field.id") }),
            el("th", { text: L("column.title") }),
            el("th", { text: L("column.status") }),
            el("th", { text: L("deliveries.columnDelivery") }),
            el("th", { text: L("field.agentHost") }),
            el("th", { text: L("deliveries.columnExcerpt") }),
            el("th", { text: L("deliveries.columnUpdatedAt") }),
            el("th", { text: L("deliveries.columnAction") })
          ])
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  // ==================== 9. Chain approvals (/ui/approvals) ====================
  // Typed comments by "<run_id>:<seq>", so that a re-render keeps them.
  const approvalDrafts = new Map();
  // An older fetch never overwrites the list drawn by a newer one.
  let approvalsRequested = 0;
  let approvalsDrawn = 0;

  // Drafts, cards and fetches of one credential must not be submitted under another.
  function resetApprovals() {
    approvalDrafts.clear();
    approvalsDrawn = ++approvalsRequested;
    if (location.pathname === "/ui/approvals") {
      dom.app.replaceChildren();
    }
  }

  // refresh keeps the current list on screen while the new one is fetched.
  async function renderApprovals(refresh) {
    const request = ++approvalsRequested;
    if (!refresh) {
      setLoading(L("approvals.title"));
    }
    const meta = await apiFetch("/meta");
    const canApprove = meta.ok && ((meta.data && meta.data.scopes) || []).includes("approve");
    const runs = [];
    let cursor = "";
    do {
      const res = await apiFetch("/chains?awaiting_approval=true" + (cursor ? "&cursor=" + encodeURIComponent(cursor) : ""));
      if (!res.ok) {
        throw i18nError(errorMessageFromResp(res, "approvals.fetchFailed"));
      }
      runs.push.apply(runs, (res.data && res.data.runs) || []);
      cursor = res.data && res.data.has_more ? res.data.next_cursor : "";
    } while (cursor && runs.length < 500);
    if (location.pathname !== "/ui/approvals" || request < approvalsDrawn) {
      return;
    }
    approvalsDrawn = request;
    const cards = runs.filter((run) => run.pending_approval).map((run) => approvalCard(run, canApprove));
    dom.app.replaceChildren.apply(dom.app, [
      el("div", { className: "page-header" }, [el("h1", { text: L("approvals.title") })])
    ].concat(cards.length ? cards : [el("div", { className: "card empty-state", text: L("approvals.empty") })]));
  }

  function approvalCard(run, canApprove) {
    const a = run.pending_approval;
    const minutes = Math.floor((a.waiting_seconds || 0) / 60);
    const lines = [
      el("h2", { text: run.title }),
      el("p", null, navLink("/ui/chains/" + encodeURIComponent(run.id), run.id, "mono")),
      el("p", { text: L("approvals.gate", { gate: a.gate, seq: a.seq, round: a.round }) }),
      el("p", { className: a.stalled ? "alert alert-error" : "muted", text: L(a.stalled ? "approvals.stalled" : "approvals.waiting", { minutes: minutes }) }),
      el("p", { className: "mono", text: a.pr ? a.repo + "#" + a.pr + " @ " + a.reviewed_commit : ".qf-chain/" + run.id + "/design.md" }),
      el("p", { text: L("approvals.verdict", { verdict: a.verdict || "" }) })
    ];
    if (!a.approver_available) {
      lines.push(el("p", { className: "alert alert-error", text: L("approvals.noApprover") }));
    }
    if (canApprove) {
      const draftKey = run.id + ":" + a.seq;
      const comment = el("textarea", { rows: 3, "aria-label": L("approvals.comment"), placeholder: L("approvals.comment"),
        value: approvalDrafts.get(draftKey) || "", onInput: () => approvalDrafts.set(draftKey, comment.value) });
      const buttons = [];
      const decide = async function (decision) {
        if (decision === "reject" && !comment.value.trim()) {
          showBanner("error", L("approvals.commentRequired"));
          return;
        }
        if (decision === "reject" && !a.rework_available && !window.confirm(t("approvals.rejectStops"))) {
          return;
        }
        buttons.forEach((b) => { b.disabled = true; });
        try {
          const res = await apiFetch("/chains/" + encodeURIComponent(run.id) + "/approval", {
            method: "POST",
            body: JSON.stringify({ seq: a.seq, decision: decision, comment: comment.value })
          });
          if (!res.ok) {
            showBanner("error", errorMessageFromResp(res, "approvals.decideFailed"));
            buttons.forEach((b) => { b.disabled = false; });
            return;
          }
          approvalDrafts.delete(draftKey);
          await renderApprovals(true);
        } catch (_err) {
          showBanner("error", L("approvals.decideFailed"));
          buttons.forEach((b) => { b.disabled = false; });
        }
      };
      buttons.push(el("button", { type: "button", className: "btn btn-primary btn-sm", text: L("approvals.approve"), onClick: () => decide("approve") }));
      buttons.push(el("button", { type: "button", className: "btn btn-sm", text: L("approvals.reject"), onClick: () => decide("reject") }));
      if (!a.rework_available) {
        lines.push(el("p", { className: "alert alert-error", text: L("approvals.rejectStops") }));
      }
      lines.push(comment, el("div", { className: "btn-row" }, buttons));
    } else {
      lines.push(el("p", { className: "muted", text: L("approvals.needScope") }));
    }
    return el("div", { className: "card" }, lines);
  }

  // ==================== Usage consumption (/ui/usage) ====================
  async function renderUsageConsumption() {
    setLoading(L("consumption.title"));
    const res = await apiFetch("/usage/consumption");
    if (!res.ok) {
      throw i18nError(errorMessageFromResp(res, "consumption.fetchFailed"));
    }
    const report = res.data || {};
    const groups = report.groups || [];

    const sections = [
      el("div", { className: "page-header" }, [el("h1", { text: L("consumption.title") })]),
      el("p", {
        className: "muted small",
        text: L("consumption.scanned", { scanned: report.scanned_done_jobs || 0, measured: report.measured_jobs || 0 })
      }),
      el("p", { className: "muted small", text: L("consumption.note") }),
      el("p", { className: "muted small", text: L("usage.windowCaveat") })
    ];
    if (groups.length === 0) {
      sections.push(el("div", { className: "card empty-state", text: L("consumption.empty") }));
    }

    const byPool = new Map();
    for (const g of groups) {
      if (!byPool.has(g.key.pool)) byPool.set(g.key.pool, []);
      byPool.get(g.key.pool).push(g);
    }
    for (const [pool, rows] of byPool) {
      sections.push(el("section", { className: "section" }, [
        el("h2", { className: "section-title mono", text: pool || "-" }),
        buildConsumptionTable(rows)
      ]));
    }
    dom.app.replaceChildren.apply(dom.app, sections);
  }

  function buildConsumptionTable(groups) {
    function statsCell(w) {
      return el("td", {
        className: "mono small",
        text: function () {
          if (w.status !== "ok") {
            return t("consumption.insufficient", { count: w.sample_count });
          }
          return w.median + "% (" + w.min + "–" + w.max + "%)";
        }
      });
    }
    function countCell(w) {
      const skipped = Object.keys(w.skipped || {}).sort().map(function (reason) {
        return reason + " " + w.skipped[reason];
      }).join(", ");
      return el("td", {
        className: "mono small",
        text: function () {
          const base = t("consumption.counts", { samples: w.sample_count, unchanged: w.unchanged_count });
          return skipped ? base + " / " + t("consumption.skipped", { reasons: skipped }) : base;
        }
      });
    }
    const rows = groups.map(function (g) {
      const x = g.excluded || {};
      return el("tr", null, [
        el("td", { text: g.key.step ? g.key.step : L("consumption.noStep") }),
        el("td", { className: "mono small", text: g.key.agent || "-" }),
        el("td", { className: "mono small", text: g.key.model || "-" }),
        el("td", { className: "mono small", text: g.key.effort || "-" }),
        statsCell(g.weekly),
        countCell(g.weekly),
        statsCell(g.short),
        countCell(g.short),
        el("td", {
          className: "small",
          text: L("consumption.excluded", {
            retried: x.retried || 0,
            notComparable: x.not_comparable || 0,
            overlapped: x.overlapped || 0
          })
        })
      ]);
    });
    const headers = [
      L("consumption.columnStep"), L("consumption.columnAgent"), L("consumption.columnModel"),
      L("consumption.columnEffort"), L("consumption.columnWeekly"), L("consumption.columnWeeklyCounts"),
      L("consumption.columnShort"), L("consumption.columnShortCounts"), L("consumption.columnExcluded")
    ];
    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [
          el("tr", null, headers.map(function (label) {
            return el("th", { text: label });
          }))
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  // ==================== 8. Agent Versions (/ui/agents) ====================
  const PR_STATE_KEYS = {
    unobserved: "reviewOutcomes.stateUnobserved",
    open: "reviewOutcomes.stateOpen",
    merged: "reviewOutcomes.stateMerged",
    closed: "reviewOutcomes.stateClosed"
  };
  const OUTCOME_CLASS_KEYS = {
    agree_ok: "reviewOutcomes.agreeOk",
    ok_then_changed: "reviewOutcomes.okThenChanged",
    ok_then_closed: "reviewOutcomes.okThenClosed",
    overruled: "reviewOutcomes.overruled",
    agree_rejected: "reviewOutcomes.agreeRejected",
    fix_followed: "reviewOutcomes.fixFollowed",
    undetermined: "reviewOutcomes.undetermined"
  };
  const PAIRING_KEYS = {
    same: "reviewOutcomes.pairingSame",
    cross: "reviewOutcomes.pairingCross",
    unknown: "reviewOutcomes.pairingUnknown"
  };
  const DECISION_COUNT_KEYS = {
    ok_passed: "reviewOutcomes.okPassed",
    ok_not_passed: "reviewOutcomes.okNotPassed",
    changes_passed: "reviewOutcomes.changesPassed",
    changes_not_passed: "reviewOutcomes.changesNotPassed",
    excluded: "reviewOutcomes.excluded"
  };

  function keyedLabel(keys, value) {
    return keys[value] ? L(keys[value]) : String(value);
  }

  function prOutcomeLine(outcome) {
    return el("p", {
      text: () => t("reviewOutcomes.chainLine", {
        state: i18n.resolve(keyedLabel(PR_STATE_KEYS, outcome.state)),
        at: formatTime(outcome.decided_at || outcome.observed_at)
      })
    });
  }

  // agreementNodes shows a rate next to its counts, marked when the sample is small.
  function agreementNodes(row) {
    const value = typeof row.agreement === "number" ? (row.agreement * 100).toFixed(1) + "%" : "-";
    return [
      el("span", { className: "mono", text: value + " (" + row.agreed + "/" + row.evaluated + ")" }),
      row.reference_only ? el("span", { className: "badge badge-warn", text: L("reviewOutcomes.reference") }) : null
    ];
  }

  function outcomeTable(headings, rows) {
    return el("div", { className: "table-wrap" }, el("table", null, [
      el("thead", null, el("tr", null, headings.map((text) => el("th", { text: text })))),
      el("tbody", null, rows.map((cells) => el("tr", null, cells.map((cell) => el("td", null, cell)))))
    ]));
  }

  function groupTable(heading, groups, name) {
    const classes = Object.keys(OUTCOME_CLASS_KEYS);
    return outcomeTable(
      [heading, L("reviewOutcomes.agreement")].concat(classes.map((c) => L(OUTCOME_CLASS_KEYS[c]))),
      groups.map((g) => [name(g), agreementNodes(g)].concat(classes.map((c) => String(g.counts[c])))));
  }

  function decisionDetails(stats) {
    const bands = stats.bands.filter((b) => b.passed + b.not_passed + b.excluded > 0);
    return [
      el("ul", null, Object.keys(DECISION_COUNT_KEYS).map((key) => el("li", {
        text: () => t(DECISION_COUNT_KEYS[key]) + ": " + stats.counts[key]
      }))),
      stats.after_decision_only > 0
        ? el("p", { className: "muted small", text: L("reviewOutcomes.afterOnly", { count: stats.after_decision_only }) })
        : null,
      bands.length === 0 ? null : outcomeTable(
        [L("reviewOutcomes.band"), L("reviewOutcomes.passed"), L("reviewOutcomes.notPassed"), L("reviewOutcomes.excluded")],
        bands.map((b) => [b.from.toFixed(1) + "-" + b.to.toFixed(1), String(b.passed), String(b.not_passed), String(b.excluded)]))
    ];
  }

  function decisionSection(judge) {
    return el("section", { className: "card section" }, [
      el("h3", { className: "mono", text: judge.model }),
      el("p", null, agreementNodes(judge))
    ].concat(decisionDetails(judge), judge.by_reviewer.map((row) =>
      el("details", { className: "advanced-box" }, [
        el("summary", null, [el("span", { className: "mono", text: row.agent + " / " + row.family + " " })]
          .concat(agreementNodes(row)))
      ].concat(decisionDetails(row))))));
  }

  // prLink links the pull request URL the server built; anything else stays text.
  function prLink(m) {
    const label = m.repo + "#" + m.pr;
    let url = null;
    try {
      url = m.pr_url ? new URL(m.pr_url) : null;
    } catch (_err) {
      url = null;
    }
    return url && url.protocol === "https:" && url.hostname === "github.com"
      ? el("a", { href: url.href, rel: "noopener noreferrer", target: "_blank", className: "mono", text: label })
      : el("span", { className: "mono", text: label });
  }

  function mismatchTable(mismatches) {
    return outcomeTable(
      ["PR", "Run", L("reviewOutcomes.job"), L("reviewOutcomes.reviewer"), L("reviewOutcomes.kind"), L("reviewOutcomes.decidedAt")],
      mismatches.map((m) => [
        prLink(m),
        navLink("/ui/chains/" + encodeURIComponent(m.run_id), m.run_id, "mono"),
        navLink("/ui/jobs/" + Number(m.job_id), "#" + m.job_id, "mono"),
        m.agent + " / " + m.family,
        el("span", { text: keyedLabel(OUTCOME_CLASS_KEYS, m.class) }),
        formatTime(m.decided_at)
      ]));
  }

  async function renderReviewOutcomes() {
    const seq = state.renderSeq;
    setLoading(L("reviewOutcomes.title"));
    const res = await apiFetch("/review-outcomes");
    if (seq !== state.renderSeq || dom.app.hidden) return;
    if (!res.ok) {
      throw i18nError(errorMessageFromResp(res, "reviewOutcomes.fetchFailed"));
    }
    const data = res.data;
    const totals = data.totals;
    const counts = totals.counts;
    const line = (key, value) => el("li", { text: () => t(key) + ": " + value });
    const section = (title, body) => el("section", { className: "section" }, [
      el("h2", { className: "section-title", text: title }), body
    ]);
    const empty = (key) => el("div", { className: "card empty-state", text: L(key) });

    const nodes = [
      el("div", { className: "page-header" }, [el("h1", { text: L("reviewOutcomes.title") })]),
      el("p", { className: "muted", text: L("reviewOutcomes.period", { from: formatTime(data.from), to: formatTime(data.to) }) })
    ];
    if (!data.enabled) {
      nodes.push(el("div", { className: "alert alert-warn", text: L("reviewOutcomes.disabled") }));
    }
    if (data.unsettled.failing > 0) {
      nodes.push(el("div", { className: "alert alert-warn", text: L("reviewOutcomes.failing", { count: data.unsettled.failing }) }));
    }
    nodes.push(el("section", { className: "card section" }, [
      el("p", null, [el("span", { text: () => t("reviewOutcomes.agreement") + ": " })].concat(agreementNodes(totals))),
      el("ul", null, [
        line("reviewOutcomes.okThenChanged", counts.ok_then_changed),
        line("reviewOutcomes.okThenClosed", counts.ok_then_closed),
        line("reviewOutcomes.sendBacks", counts.ok_then_changed + counts.ok_then_closed),
        line("reviewOutcomes.overruled", counts.overruled),
        line("reviewOutcomes.agreeOk", counts.agree_ok),
        line("reviewOutcomes.agreeRejected", counts.agree_rejected),
        line("reviewOutcomes.fixFollowed", counts.fix_followed),
        line("reviewOutcomes.undetermined", counts.undetermined)
      ]),
      el("p", { className: "muted small", text: L("reviewOutcomes.estimateNote") }),
      el("p", { className: "muted small", text: L("reviewOutcomes.unsettled", {
        open: data.unsettled.open, unobserved: data.unsettled.unobserved
      }) })
    ]));
    if (totals.evaluated + counts.fix_followed + counts.undetermined === 0) {
      nodes.push(empty("reviewOutcomes.empty"));
    } else {
      nodes.push(
        section(L("reviewOutcomes.byReviewer"),
          groupTable(L("reviewOutcomes.reviewer"), data.by_reviewer, (g) => g.agent + " / " + g.family)),
        section(L("reviewOutcomes.byPairing"),
          groupTable(L("reviewOutcomes.pairing"), data.by_pairing,
            (g) => el("span", { text: keyedLabel(PAIRING_KEYS, g.pairing) }))));
    }
    nodes.push(section("Decision 1", data.decision1.length === 0
      ? empty("reviewOutcomes.noDecisions")
      : el("div", null, data.decision1.map(decisionSection))));
    nodes.push(section(L("reviewOutcomes.mismatches"), data.mismatches.length === 0
      ? empty("reviewOutcomes.noMismatches")
      : mismatchTable(data.mismatches)));
    if (data.mismatches_truncated) {
      nodes.push(el("p", { className: "muted small", text: L("reviewOutcomes.truncated") }));
    }
    dom.app.replaceChildren.apply(dom.app, nodes);
  }

  async function renderAgentVersions() {
    setLoading(L("agents.title"));
    const [agentsRes, eventsRes] = await Promise.all([
      apiFetch("/agents"),
      apiFetch("/agents/events?limit=50")
    ]);
    if (!agentsRes.ok) {
      throw i18nError(errorMessageFromResp(agentsRes, "agents.fetchFailed"));
    }
    const matrix = agentsRes.data || {};
    const events = (eventsRes.ok && eventsRes.data && Array.isArray(eventsRes.data.events))
      ? eventsRes.data.events
      : [];

    const checkBtn = el("button", {
      type: "button",
      className: "btn btn-primary btn-sm",
      text: L("agents.checkNow"),
      onClick: async function () {
        checkBtn.disabled = true;
        i18n.setText(checkBtn, L("agents.checking"));
        try {
          const res = await apiFetch("/agents/check", { method: "POST" });
          if (!res.ok) {
            showBanner("error", errorMessageFromResp(res, "agents.probeFailed"));
            checkBtn.disabled = false;
            i18n.setText(checkBtn, L("agents.checkNow"));
            return;
          }
          const newEvents = (res.data && Array.isArray(res.data.events)) ? res.data.events : [];
          showBanner(
            res.data && res.data.has_drift ? "warn" : "success",
            L("agents.probeDone", { count: newEvents.length })
          );
          await renderAgentVersions();
        } catch (err) {
          if (!err || err.status !== 401) {
            showBanner("error", errorAlert("agents.probeError", err));
            checkBtn.disabled = false;
            i18n.setText(checkBtn, L("agents.checkNow"));
          }
        }
      }
    });

    const sections = [
      el("div", { className: "page-header" }, [
        el("h1", { text: L("agents.title") }),
        el("div", { className: "btn-row" }, [checkBtn])
      ])
    ];

    const summaries = Array.isArray(matrix.summaries) ? matrix.summaries : [];
    const driftedAgents = summaries.filter(function (s) { return s && s.drifted; });
    if (matrix.has_drift && driftedAgents.length > 0) {
      const driftNames = driftedAgents.map(function (s) { return s.agent; }).join(", ");
      const manualHosts = [];
      for (const s of driftedAgents) {
        if (Array.isArray(s.manual_update_hosts)) {
          for (const h of s.manual_update_hosts) {
            manualHosts.push(s.agent + "@" + h);
          }
        }
      }
      const alertMsg = function () {
        const manual = manualHosts.length > 0
          ? t("agents.driftManual", { hosts: manualHosts.join(", ") })
          : "";
        return t("agents.driftAlert", { agents: driftNames }) + manual;
      };
      sections.push(el("div", { className: "alert alert-warn agent-drift-alert", text: alertMsg }));
    }

    if (summaries.length > 0) {
      sections.push(
        el("section", { className: "section" }, [
          el("h2", { className: "section-title", text: L("agents.driftSummary") }),
          buildAgentSummaryCards(summaries)
        ])
      );
    }

    sections.push(
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("agents.matrix") }),
        buildAgentMatrixTable(matrix)
      ])
    );

    if (matrix.limitation_note) {
      // The server sends this note in Japanese only, so the UI shows its own copy.
      sections.push(el("p", { className: "muted small", text: L("agents.limitationNote") }));
    }

    sections.push(
      el("section", { className: "section" }, [
        el("h2", { className: "section-title", text: L("agents.events") }),
        buildAgentEventsTable(events)
      ])
    );

    dom.app.replaceChildren.apply(dom.app, sections);
  }

  function buildAgentSummaryCards(summaries) {
    const cards = summaries.map(function (s) {
      const cardClass = "card agent-card" + (s.drifted ? " agent-card-drift" : "");
      const badges = [
        el("span", {
          className: "badge " + (s.drifted ? "badge-drift" : "badge-ok"),
          text: s.drifted ? "DRIFT" : "OK"
        })
      ];
      if (!s.comparable && Array.isArray(s.versions) && s.versions.length > 0) {
        badges.push(el("span", { className: "badge badge-warn", text: L("agents.notComparable") }));
      }

      const details = [];
      if (s.max_version) {
        details.push(el("div", { className: "small mono", text: L("agents.maxVersion", { version: s.max_version }) }));
      }
      if (Array.isArray(s.lagging_hosts) && s.lagging_hosts.length > 0) {
        details.push(el("div", { className: "small", text: L("agents.laggingHosts", { hosts: s.lagging_hosts.join(", ") }) }));
      }
      if (Array.isArray(s.manual_update_hosts) && s.manual_update_hosts.length > 0) {
        details.push(el("div", {
          className: "small agent-manual-note",
          text: L("agents.manualHosts", { hosts: s.manual_update_hosts.join(", ") })
        }));
      }
      if (Array.isArray(s.pinned_hosts) && s.pinned_hosts.length > 0) {
        details.push(el("div", { className: "small muted", text: "pinned: " + s.pinned_hosts.join(", ") }));
      }
      if (Array.isArray(s.failed_hosts) && s.failed_hosts.length > 0) {
        details.push(el("div", { className: "small agent-error-note", text: L("agents.failedHosts", { hosts: s.failed_hosts.join(", ") }) }));
      }
      if (details.length === 0) {
        details.push(el("div", { className: "small muted", text: L("agents.noDetails") }));
      }

      return el("div", { className: cardClass }, [
        el("div", { className: "agent-card-header" }, [
          el("span", { className: "mono agent-card-name", text: s.agent }),
          el("span", { className: "agent-card-badges" }, badges)
        ]),
        el("div", { className: "agent-card-body" }, details)
      ]);
    });
    return el("div", { className: "agent-summary-grid" }, cards);
  }

  function buildAgentMatrixTable(matrix) {
    const hosts = Array.isArray(matrix.hosts) ? matrix.hosts : [];
    const agents = Array.isArray(matrix.agents) ? matrix.agents : [];
    const entries = Array.isArray(matrix.entries) ? matrix.entries : [];

    if (hosts.length === 0 || agents.length === 0) {
      return el("div", { className: "card empty-state", text: L("agents.notConfigured") });
    }

    const cellMap = new Map();
    for (const entry of entries) {
      if (entry) {
        cellMap.set(entry.host + "\x00" + entry.agent, entry);
      }
    }

    const headerCells = [el("th", { text: L("column.host") })];
    for (const a of agents) {
      headerCells.push(el("th", { className: "mono", text: a }));
    }

    const rows = hosts.map(function (h) {
      const tds = [el("td", { className: "mono", text: h })];
      for (const a of agents) {
        const c = cellMap.get(h + "\x00" + a);
        tds.push(buildAgentMatrixCell(c));
      }
      return el("tr", null, tds);
    });

    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [el("tr", null, headerCells)]),
        el("tbody", null, rows)
      ])
    ]);
  }

  function buildAgentMatrixCell(c) {
    if (!c || !c.status) {
      const notes = [el("span", { className: "muted", text: L("agents.unchecked") })];
      if (c && c.pinned) {
        notes.push(el("span", { className: "badge badge-pinned", text: "pinned: " + c.pin }));
      }
      if (c && c.manual_update) {
        notes.push(el("span", { className: "badge badge-manual", text: L("agents.manualBadge") }));
      }
      return el("td", { className: "agent-cell" }, [el("div", { className: "agent-cell-main" }, notes)]);
    }

    let tdClass = "agent-cell";
    if (c.behind) {
      tdClass += " agent-cell-drift";
    } else if (c.pinned) {
      tdClass += " agent-cell-pinned";
    } else if (c.status === "error" || c.status === "not_found") {
      tdClass += " agent-cell-error";
    }

    const topNodes = [];
    if (c.status === "ok") {
      topNodes.push(el("span", { className: "mono agent-ver-text", text: c.version || "-" }));
    } else {
      topNodes.push(el("span", {
        className: "badge badge-" + String(c.status).replace(/[^a-zA-Z0-9_-]/g, ""),
        text: c.status
      }));
    }

    if (c.pinned) {
      const pinText = c.pin_mismatch ? L("agents.pinMismatch", { pin: c.pin }) : ("pinned: " + c.pin);
      topNodes.push(el("span", { className: "badge badge-pinned", text: pinText }));
    }
    if (c.behind) {
      topNodes.push(el("span", { className: "badge badge-behind", text: L("agents.behind") }));
    }
    if (c.status === "ok" && !c.comparable) {
      topNodes.push(el("span", { className: "badge badge-warn", text: L("agents.notComparable") }));
    }
    if (c.manual_update) {
      topNodes.push(el("span", { className: "badge badge-manual", text: L("agents.manualBadge") }));
    }

    const cellChildren = [el("div", { className: "agent-cell-main" }, topNodes)];
    if (c.status !== "ok" && c.error_detail) {
      cellChildren.push(el("div", { className: "small agent-error-note", text: c.error_detail }));
    } else if (c.version_raw && c.version_raw !== c.version) {
      cellChildren.push(el("div", { className: "small muted mono", text: c.version_raw }));
    }
    if (c.checked_at) {
      cellChildren.push(el("div", { className: "mono small muted", text: formatTime(c.checked_at) }));
    }

    return el("td", { className: tdClass }, cellChildren);
  }

  function buildAgentEventsTable(events) {
    if (!events || events.length === 0) {
      return el("div", { className: "card empty-state", text: L("agents.noEvents") });
    }
    const rows = events.map(function (ev) {
      let changeText = "-";
      if (ev.old_version || ev.new_version) {
        changeText = (ev.old_version || "-") + " -> " + (ev.new_version || "-");
      }
      const detailNodes = [el("span", { text: ev.detail || "-" })];
      if (ev.manual_update) {
        detailNodes.push(document.createTextNode(" "));
        detailNodes.push(el("span", { className: "badge badge-manual", text: L("agents.manualBadge") }));
      }
      return el("tr", null, [
        el("td", { className: "mono small", text: "#" + ev.id }),
        el("td", { className: "mono small muted", text: formatTime(ev.created_at) }),
        el("td", null, [statusBadge(ev.event_type)]),
        el("td", { className: "mono small", text: ev.agent || "-" }),
        el("td", { className: "mono small", text: ev.host || "-" }),
        el("td", { className: "mono small", text: changeText }),
        el("td", { className: "small" }, detailNodes)
      ]);
    });
    return el("div", { className: "table-wrap" }, [
      el("table", null, [
        el("thead", null, [
          el("tr", null, [
            el("th", { text: L("field.id") }),
            el("th", { text: L("agents.columnTime") }),
            el("th", { text: L("agents.columnType") }),
            el("th", { text: L("agents.columnAgent") }),
            el("th", { text: L("column.host") }),
            el("th", { text: L("agents.columnChange") }),
            el("th", { text: L("agents.columnDetail") })
          ])
        ]),
        el("tbody", null, rows)
      ])
    ]);
  }

  // ==================== Job Notifications (docs/14) ====================
  const listRefresher = notifyHelper.createRefresher({
    refresh: refreshListView,
    delayMs: 500,
    retryMs: 2000
  });

  function getNotificationCtor() {
    return typeof window.Notification === "function" ? window.Notification : null;
  }

  const notificationPresenter = notifyHelper.createNotificationPresenter({
    // Absent in insecure contexts and some private browsing modes.
    getServiceWorker: function () { return navigator.serviceWorker || null; },
    getNotification: getNotificationCtor,
    getUserAgent: function () { return navigator.userAgent; },
    // Read when about to display: the toggle may change while the worker is activating.
    isEnabled: function () { return notifyController.isEnabled(); },
    focus: function () { window.focus(); },
    openJob: function (jobID) { navigate("/ui/jobs/" + jobID); },
    refreshApprovals: function () {
      if (location.pathname !== "/ui/approvals" || !hasCredentialsConfigured()) return;
      renderApprovals(true).catch(function () {
        showBanner("error", L("approvals.fetchFailed"));
      });
    }
  });

  // The latest view of the notification toggle (docs/14); the Web Push view is added to
  // it when the button is drawn (docs/16).
  let notifyView = { enabled: false, problemKey: "" };

  // notifyLabelKey names the state of the toggle together with the Web Push state.
  function notifyLabelKey(enabled, state) {
    if (!enabled) {
      // Notifications are off here, but pushes may still arrive.
      if (state === "removing") {
        return "push.labelRemoving";
      }
      return state === "unconfirmed" ? "push.labelUnconfirmed" : "header.notify";
    }
    if (state === "active") {
      return "push.labelActive";
    }
    if (state === "pending") {
      return "push.labelPending";
    }
    if (state === "unsupported" || state === "server-off") {
      return "push.labelTabOnly";
    }
    // Otherwise an earlier registration may still deliver.
    return state === "off" ? "header.notify" : "push.labelUnchecked";
  }

  function renderNotifyButton() {
    const view = notifyView;
    const push = pushController.view();
    const removal = !view.enabled &&
      (push.state === "removing" || push.state === "unconfirmed");
    i18n.setText(dom.btnNotify, L(notifyLabelKey(view.enabled, push.state)));
    dom.btnNotify.setAttribute("aria-pressed", view.enabled ? "true" : "false");
    // An active subscription still delivers when only the event stream has a problem.
    dom.btnNotify.classList.toggle("notify-problem",
      Boolean(view.problemKey) && push.state !== "active");
    i18n.setAttr(dom.btnNotify, "title", function () {
      return [
        t(view.problemKey || (view.enabled ? "notify.toggleOn" : "notify.toggleOff")),
        view.enabled || removal ? t(push.messageKey) : "",
        t("push.iosNote")
      ].filter(Boolean).join("\n");
    });
  }

  const pushController = notifyHelper.createPushController({
    isSupported: function () {
      return window.isSecureContext !== false && Boolean(navigator.serviceWorker) &&
        typeof window.PushManager === "function";
    },
    getRegistration: notificationPresenter.register,
    findRegistration: function () {
      return navigator.serviceWorker.getRegistration("/ui/");
    },
    // Not apiFetch: a token without the operate scope must not open the auth gate.
    fetch: function (url, opts) { return window.fetch(url, opts); },
    getToken: getStoredToken,
    isEnabled: function () { return notifyController.isEnabled(); },
    onChange: function () { renderNotifyButton(); }
  });

  const notifyController = notifyHelper.createNotifyController({
    storage: {
      getItem: function (key) { return localStorage.getItem(key); },
      setItem: function (key, value) { localStorage.setItem(key, value); }
    },
    getNotification: getNotificationCtor,
    isSecureContext: function () { return window.isSecureContext !== false; },
    hasCredentials: hasCredentialsConfigured,
    hasToken: function () { return getStoredToken() !== ""; },
    createStream: function (handlers) {
      return notifyHelper.createEventStream(Object.assign({
        url: "/events",
        fetch: function (url, opts) { return window.fetch(url, opts); },
        getToken: getStoredToken
      }, handlers));
    },
    prepare: function () { void notificationPresenter.register(); },
    notify: notifyHelper.createJobNotifier({
      getNotification: getNotificationCtor,
      show: notificationPresenter.show,
      onError: function () {
        showBanner("error", L("notify.showFailed"));
      }
    }),
    onListChanged: function () { listRefresher.request(); },
    isIOS: function () {
      return notifyHelper.isIOS(navigator.userAgent, navigator.maxTouchPoints);
    },
    onChange: function (view) {
      notifyView = view;
      renderNotifyButton();
      void pushController.sync();
    },
    onMessage: function (_message, key) { showBanner("error", L(key)); },
    onUnauthorized: function (_message, key) {
      // Do not wipe a token the user is already typing.
      if (dom.authGate.hidden) {
        showAuthGate(L(key));
      }
    }
  });

  // ==================== Global Event Wiring ====================
  async function tryConnect(tokenValue, noAuth) {
    dom.authError.hidden = true;
    // The open stream belongs to the previous credentials.
    notifyController.stop();
    if (noAuth ? !isNoAuthMode() : tokenValue !== getStoredToken()) {
      resetApprovals();
    }
    if (noAuth) {
      sessionStorage.removeItem(TOKEN_KEY);
      sessionStorage.setItem(AUTH_MODE_KEY, "none");
    } else {
      sessionStorage.setItem(TOKEN_KEY, tokenValue);
      sessionStorage.removeItem(AUTH_MODE_KEY);
    }

    try {
      const res = await apiFetch("/status");
      if (!res.ok) {
        i18n.setText(dom.authError, errorMessageFromResp(res, "auth.connectFailed"));
        dom.authError.hidden = false;
        return;
      }
      state.status = res.data;
      hideAuthGate();
      notifyController.restart();
      await refreshHeaderMeta();
      await renderCurrentRoute();
    } catch (err) {
      if (err && err.status === 401) {
        sessionStorage.removeItem(AUTH_MODE_KEY);
        return;
      }
      i18n.setText(dom.authError, errorAlert("auth.connectError", err));
      dom.authError.hidden = false;
    }
  }

  dom.authForm.addEventListener("submit", function (ev) {
    ev.preventDefault();
    const token = dom.authTokenInput.value.trim();
    if (!token) {
      i18n.setText(dom.authError, L("auth.tokenMissing"));
      dom.authError.hidden = false;
      return;
    }
    void tryConnect(token, false);
  });

  dom.btnConnectNoAuth.addEventListener("click", function () {
    void tryConnect("", true);
  });

  // After turning notifications on, say whether they also arrive with the page closed;
  // after turning them off, say if pushes may still arrive.
  async function toggleNotifications() {
    const wasEnabled = notifyController.isEnabled();
    const before = pushController.view().state;
    // Until a removal is confirmed, the button retries it instead of turning on.
    if (!wasEnabled && (before === "removing" || before === "unconfirmed")) {
      const retried = await pushController.sync();
      if (retried.state === "unconfirmed") {
        showBanner("error", L(retried.messageKey));
      } else if (retried.state === "off") {
        showBanner("success", L("push.removed"));
      }
      return;
    }
    await notifyController.toggle();
    if (wasEnabled) {
      const removed = await pushController.settled();
      if (removed.state === "unconfirmed") {
        showBanner("error", L(removed.messageKey));
      }
      return;
    }
    if (!notifyController.isEnabled()) {
      return;
    }
    const view = await pushController.settled();
    // A problem of the event stream has its own banner, which stays.
    if (view.state !== "off" && !notifyView.problemKey && notifyController.isEnabled()) {
      showBanner(view.state === "active" ? "success" : "info", function () {
        return t("push.banner", { message: t(view.messageKey), note: t("push.iosNote") });
      });
    }
  }

  dom.btnNotify.addEventListener("click", function () {
    clearBanner();
    void toggleNotifications();
  });

  ["input", "change"].forEach(function (type) {
    dom.app.addEventListener(type, function () {
      state.viewDirty = true;
    });
  });

  dom.btnRefresh.addEventListener("click", function () {
    clearBanner();
    void refreshHeaderMeta();
    void renderCurrentRoute();
  });

  // ==================== Rough Tasks Views (Issue #240) ====================
  function roughStatusBadge(status) {
    const key = roughStatusLabelKey(status);
    return el("span", {
      className: "badge badge-" + String(status || "idle").replace(/[^a-zA-Z0-9_-]/g, ""),
      text: key ? L(key) : String(status || "-")
    });
  }

  function roughItemStatusBadge(status) {
    const key = roughItemStatusLabelKey(status);
    return el("span", {
      className: "badge badge-" + String(status || "pending").replace(/[^a-zA-Z0-9_-]/g, ""),
      text: key ? L(key) : String(status || "-")
    });
  }

  async function renderRoughTasksList() {
    setLoading(L("rough.title"));
    if (!state.meta) {
      await refreshHeaderMeta();
    }
    const res = await apiFetch("/rough-tasks?limit=100");
    if (!res.ok) {
      dom.app.replaceChildren(
        el("div", { className: "page-header" }, [el("h1", { text: L("rough.title") })]),
        el("div", { className: "alert alert-error", text: errorMessageFromResp(res, "rough.fetchFailed") })
      );
      return;
    }
    const tasks = (res.data && Array.isArray(res.data.tasks)) ? res.data.tasks : [];

    const header = el("div", { className: "page-header" }, [
      el("h1", { id: "rough-list-heading", text: L("rough.title") })
    ]);

    // Table card
    let listNode;
    if (tasks.length === 0) {
      listNode = el("div", { className: "card empty-state", text: L("rough.empty") });
    } else {
      const tbody = el("tbody", {}, tasks.map(function (task) {
        const modelText = task.model || task.agent
          ? [task.agent, task.model, task.effort].filter(Boolean).join(" / ")
          : L("rough.autoAtStart");
        const progressText = String(task.done_items || 0) + " / " + String(task.total_items || 0);
        const statusCell = el("td", {}, [roughStatusBadge(task.status)]);
        if (task.status === "quota_waiting" && task.latest_run && task.latest_run.retry_after) {
          statusCell.appendChild(el("div", {
            className: "small muted",
            text: formatTime(task.latest_run.retry_after)
          }));
        }
        return el("tr", {}, [
          el("td", {}, [navLink("/ui/rough-tasks/" + encodeURIComponent(task.id), task.title, "link")]),
          statusCell,
          el("td", { className: "mono small", text: task.host + ":" + task.workdir }),
          el("td", { className: "mono small", text: modelText }),
          el("td", { className: "mono small", text: progressText }),
          el("td", { className: "small muted", text: formatTime(task.updated_at) })
        ]);
      }));
      listNode = el("div", { className: "card" }, [
        el("div", {
          tabindex: "0",
          role: "region",
          "aria-labelledby": "rough-list-heading",
          className: "table-wrap rough-table-wrap"
        }, [
          el("table", {}, [
            el("thead", {}, [
              el("tr", {}, [
                el("th", { text: L("rough.colTitle") }),
                el("th", { text: L("rough.colStatus") }),
                el("th", { text: L("rough.colTarget") }),
                el("th", { text: L("rough.colModel") }),
                el("th", { text: L("rough.colProgress") }),
                el("th", { text: L("rough.colUpdated") })
              ])
            ]),
            tbody
          ])
        ])
      ]);
    }

    // Create form card
    const hosts = (state.meta && Array.isArray(state.meta.hosts)) ? state.meta.hosts : [];
    const agents = (state.meta && Array.isArray(state.meta.agents)) ? state.meta.agents : [];
    const titleInput = el("input", { type: "text", required: true });
    let hostInput;
    if (hosts.length > 0) {
      hostInput = el("select", { required: true }, hosts.map(function (h) {
        return el("option", { value: h, text: h });
      }));
    } else {
      hostInput = el("input", { type: "text", required: true });
    }
    const workdirInput = el("input", { type: "text", required: true });
    const agentSelect = el("select", {}, [
      el("option", { value: "", text: L("rough.autoRecommended") })
    ].concat(agents.map(function (a) {
      return el("option", { value: a, text: a });
    })));
    const modelInput = el("input", { type: "text" });
    const effortInput = el("input", { type: "text" });
    const itemsTextarea = el("textarea", { rows: "4" });
    const formErr = el("div", { className: "alert alert-error", hidden: true });

    async function submitCreate(autoStart) {
      formErr.hidden = true;
      const rawLines = String(itemsTextarea.value || "").split("\n")
        .map(function (s) { return s.trim(); })
        .filter(Boolean);
      const payload = {
        title: String(titleInput.value || "").trim(),
        host: String(hostInput.value || "").trim(),
        workdir: String(workdirInput.value || "").trim(),
        agent: String(agentSelect.value || "").trim(),
        model: String(modelInput.value || "").trim(),
        effort: String(effortInput.value || "").trim(),
        items: rawLines.map(function (line) { return { title: line }; }),
        auto_start: Boolean(autoStart)
      };
      const createRes = await apiFetch("/rough-tasks", {
        method: "POST",
        body: JSON.stringify(payload)
      });
      if (!createRes.ok) {
        i18n.setText(formErr, errorMessageFromResp(createRes, "rough.createFailed"));
        formErr.hidden = false;
        return;
      }
      showBanner("success", L("rough.created"));
      const createdTask = createRes.data && createRes.data.task;
      if (createdTask && createdTask.id) {
        navigate("/ui/rough-tasks/" + encodeURIComponent(createdTask.id));
      } else {
        await renderRoughTasksList();
      }
    }

    const createForm = el("form", {
      className: "form-stack",
      onSubmit: function (ev) {
        ev.preventDefault();
        void submitCreate(false);
      }
    }, [
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("rough.fieldTitle") }),
        titleInput
      ]),
      el("div", { className: "rough-grid" }, [
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldHost") }),
          hostInput
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldWorkdir") }),
          workdirInput
        ])
      ]),
      el("div", { className: "rough-grid" }, [
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldAgent") }),
          agentSelect
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldModel") }),
          modelInput
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldEffort") }),
          effortInput
        ])
      ]),
      el("label", { className: "field" }, [
        el("span", { className: "field-label", text: L("rough.fieldItems") }),
        itemsTextarea,
        el("span", { className: "small muted", text: L("rough.fieldItemsHint") })
      ]),
      formErr,
      el("div", { className: "btn-row" }, [
        el("button", { type: "submit", className: "btn btn-primary", text: L("rough.createSubmit") }),
        el("button", {
          type: "button",
          className: "btn",
          text: L("rough.createAndStart"),
          onClick: function () { void submitCreate(true); }
        })
      ])
    ]);

    const createCard = el("div", { className: "card" }, [
      el("h2", { className: "section-title", text: L("rough.createHeading") }),
      createForm
    ]);

    dom.app.replaceChildren(header, listNode, createCard);
  }

  async function renderRoughTaskDetail(taskID) {
    setLoading(L("rough.title"));
    if (!state.meta) {
      await refreshHeaderMeta();
    }
    const res = await apiFetch("/rough-tasks/" + encodeURIComponent(taskID));
    if (!res.ok || !res.data || !res.data.task) {
      dom.app.replaceChildren(
        el("div", { className: "page-header" }, [
          navLink("/ui/rough-tasks", L("rough.backToList"), "btn btn-sm btn-ghost")
        ]),
        el("div", { className: "alert alert-error", text: errorMessageFromResp(res, "rough.fetchFailed") })
      );
      return;
    }
    const task = res.data.task;
    const items = Array.isArray(res.data.items) ? res.data.items : [];
    const runs = Array.isArray(res.data.runs) ? res.data.runs : [];
    const isActive = task.status === "running" || task.status === "quota_waiting";

    async function doAction(path, method, bodyObj, successKey) {
      const opts = { method: method };
      if (bodyObj !== undefined) {
        opts.body = JSON.stringify(bodyObj);
      }
      const r = await apiFetch(path, opts);
      if (!r.ok) {
        showBanner("error", errorMessageFromResp(r, "rough.actionFailed"));
        return false;
      }
      if (successKey) {
        showBanner("success", L(successKey));
      }
      await renderRoughTaskDetail(taskID);
      return true;
    }

    // Header + Control Bar
    const header = el("div", { className: "page-header" }, [
      el("div", {}, [
        navLink("/ui/rough-tasks", L("rough.backToList"), "btn btn-sm btn-ghost"),
        el("h1", { text: task.title })
      ]),
      el("div", { className: "btn-row" }, [
        roughStatusBadge(task.status),
        el("button", {
          type: "button",
          className: "btn btn-sm btn-primary",
          text: L("rough.start"),
          onClick: function () { void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/start", "POST"); }
        }),
        el("button", {
          type: "button",
          className: "btn btn-sm",
          text: L("rough.pause"),
          onClick: function () { void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/pause", "POST", { cancel_running: false }); }
        }),
        el("button", {
          type: "button",
          className: "btn btn-sm btn-ghost",
          text: L("rough.pauseCancel"),
          onClick: function () { void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/pause", "POST", { cancel_running: true }); }
        }),
        el("button", {
          type: "button",
          className: "btn btn-sm btn-danger",
          text: L("rough.delete"),
          onClick: async function () {
            if (!window.confirm(t("rough.deleteConfirm"))) return;
            const r = await apiFetch("/rough-tasks/" + encodeURIComponent(taskID) + "?force=true", { method: "DELETE" });
            if (!r.ok) {
              showBanner("error", errorMessageFromResp(r, "rough.actionFailed"));
              return;
            }
            navigate("/ui/rough-tasks");
          }
        })
      ])
    ]);

    const blocks = [header];

    // Quota waiting banner
    if (task.status === "quota_waiting") {
      const latest = task.latest_run || (runs.length > 0 ? runs[0] : null);
      blocks.push(el("div", {
        className: "alert alert-warn",
        text: L("rough.quotaWaitingBanner", {
          pool: task.pool || "-",
          retries: latest ? String(latest.rate_limit_retries || 0) : "0",
          retryAfter: latest && latest.retry_after ? formatTime(latest.retry_after) : "-"
        })
      }));
    }
    if (task.last_error) {
      blocks.push(el("div", { className: "alert alert-error", text: task.last_error }));
    }

    // Session & Settings card
    const summaryRows = [
      el("div", {}, [el("span", { className: "small muted", text: L("rough.workdir") }), el("div", { className: "mono", text: task.host + ":" + task.workdir })]),
      el("div", {}, [el("span", { className: "small muted", text: L("rough.provider") }), el("div", { className: "mono", text: task.agent ? (task.agent + (task.model ? " / " + task.model : "")) : L("rough.autoAtStart") })]),
      el("div", {}, [el("span", { className: "small muted", text: L("rough.pool") }), el("div", { className: "mono", text: task.pool || "-" })]),
      el("div", {}, [el("span", { className: "small muted", text: L("rough.session") }), el("div", { className: "mono small", text: task.session_id || L("rough.sessionNone") })])
    ];

    const sameModelInput = el("input", { type: "text", value: task.model || "", disabled: isActive });
    const sameEffortInput = el("input", { type: "text", value: task.effort || "", disabled: isActive });
    const settingsForm = el("form", {
      className: "form-stack",
      onSubmit: function (ev) {
        ev.preventDefault();
        void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/settings", "PATCH", {
          model: String(sameModelInput.value || "").trim(),
          effort: String(sameEffortInput.value || "").trim()
        }, "rough.settingsSaved");
      }
    }, [
      el("h2", { className: "section-title", text: L("rough.settingsHeading") }),
      el("div", { className: "rough-grid" }, [
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldModel") }),
          sameModelInput
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.fieldEffort") }),
          sameEffortInput
        ])
      ]),
      el("div", { className: "btn-row" }, [
        el("button", { type: "submit", className: "btn btn-sm", disabled: isActive, text: L("rough.saveSettings") })
      ])
    ]);

    const agents = (state.meta && Array.isArray(state.meta.agents)) ? state.meta.agents : [];
    const switchAgentInput = agents.length > 0
      ? el("select", { disabled: isActive }, [el("option", { value: "", text: L("rough.autoRecommended") })].concat(agents.map(function (a) {
        return el("option", { value: a, text: a, selected: a === task.agent });
      })))
      : el("input", { type: "text", value: task.agent || "", disabled: isActive });
    const switchModelInput = el("input", { type: "text", value: "", disabled: isActive });
    const handoffInput = el("textarea", { rows: "3", placeholder: L("rough.handoffPlaceholder"), disabled: isActive });
    const switchDetails = el("details", { className: "rough-details" }, [
      el("summary", { text: L("rough.switchProviderSummary") }),
      el("form", {
        className: "form-stack",
        onSubmit: function (ev) {
          ev.preventDefault();
          void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/settings", "PATCH", {
            agent: String(switchAgentInput.value || "").trim(),
            model: String(switchModelInput.value || "").trim(),
            new_session: true,
            handoff_note: String(handoffInput.value || "").trim()
          }, "rough.settingsSaved");
        }
      }, [
        el("div", { className: "rough-grid" }, [
          el("label", { className: "field" }, [
            el("span", { className: "field-label", text: L("rough.fieldAgent") }),
            switchAgentInput
          ]),
          el("label", { className: "field" }, [
            el("span", { className: "field-label", text: L("rough.fieldModel") }),
            switchModelInput
          ])
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.handoffNote") }),
          handoffInput
        ]),
        el("div", { className: "btn-row" }, [
          el("button", { type: "submit", className: "btn btn-sm btn-primary", disabled: isActive, text: L("rough.switchProviderSubmit") })
        ])
      ])
    ]);

    blocks.push(el("div", { className: "card" }, [
      el("div", { className: "rough-grid" }, summaryRows),
      settingsForm,
      switchDetails
    ]));

    // Manual Prompt Input card (Spec #5)
    const promptTextarea = el("textarea", { rows: "3", required: true, placeholder: L("rough.promptPlaceholder") });
    const resumeTodosCheck = el("input", { type: "checkbox" });
    const promptForm = el("form", {
      className: "form-stack",
      onSubmit: function (ev) {
        ev.preventDefault();
        const body = { prompt: String(promptTextarea.value || "").trim() };
        if (resumeTodosCheck.checked) {
          body.resume_todos = true;
        }
        void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/prompt", "POST", body, "rough.promptSent");
      }
    }, [
      el("h2", { className: "section-title", text: L("rough.promptHeading") }),
      promptTextarea,
      el("label", { className: "checkbox-label" }, [
        resumeTodosCheck,
        el("span", { text: L("rough.promptResumeTodos") })
      ]),
      el("div", { className: "btn-row" }, [
        el("button", {
          type: "submit",
          className: "btn btn-primary",
          text: isActive ? L("rough.promptInterruptActive") : L("rough.promptResumeIdle")
        })
      ])
    ]);
    blocks.push(el("div", { className: "card" }, [promptForm]));

    // Todo List card (AC 1 & AC 2)
    const pendingTodos = items.filter(function (it) { return it.kind === "todo" && it.status === "pending"; });
    async function movePendingTodo(itemID, delta) {
      const idx = pendingTodos.findIndex(function (it) { return it.id === itemID; });
      const nextIdx = idx + delta;
      if (idx < 0 || nextIdx < 0 || nextIdx >= pendingTodos.length) return;
      const ids = pendingTodos.map(function (it) { return it.id; });
      const tmp = ids[idx];
      ids[idx] = ids[nextIdx];
      ids[nextIdx] = tmp;
      await doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/items/reorder", "POST", { item_ids: ids });
    }

    const todoRows = items.length === 0
      ? [el("div", { className: "empty-state", text: L("rough.todoEmpty") })]
      : items.map(function (it) {
        const pendingIdx = pendingTodos.findIndex(function (p) { return p.id === it.id; });
        const actions = [];
        if (pendingIdx >= 0) {
          actions.push(el("button", {
            type: "button",
            className: "btn btn-sm btn-ghost",
            disabled: pendingIdx === 0,
            text: L("rough.moveUp"),
            onClick: function () { void movePendingTodo(it.id, -1); }
          }));
          actions.push(el("button", {
            type: "button",
            className: "btn btn-sm btn-ghost",
            disabled: pendingIdx === pendingTodos.length - 1,
            text: L("rough.moveDown"),
            onClick: function () { void movePendingTodo(it.id, 1); }
          }));
        }
        if (it.status !== "running") {
          actions.push(el("button", {
            type: "button",
            className: "btn btn-sm btn-ghost",
            text: L("rough.deleteItem"),
            onClick: function () { void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/items/" + encodeURIComponent(it.id), "DELETE"); }
          }));
        }
        const metaLine = el("div", { className: "btn-row" }, [
          el("span", { className: "badge", text: it.kind === "prompt" ? L("rough.kindPrompt") : L("rough.kindTodo") }),
          roughItemStatusBadge(it.status),
          el("strong", { text: it.title })
        ]);
        const mainChildren = [metaLine];
        if (it.body) {
          mainChildren.push(el("div", { className: "small muted", text: it.body }));
        }
        if (it.completion_note) {
          mainChildren.push(el("div", { className: "small", text: it.completion_note }));
        }
        return el("div", { className: "rough-todo-row" }, [
          el("div", { className: "rough-todo-main" }, mainChildren),
          el("div", { className: "rough-todo-actions" }, actions)
        ]);
      });

    const addItemTitle = el("input", { type: "text", required: true });
    const addItemBody = el("input", { type: "text" });
    const addItemForm = el("form", {
      className: "form-stack",
      onSubmit: function (ev) {
        ev.preventDefault();
        void doAction("/rough-tasks/" + encodeURIComponent(taskID) + "/items", "POST", {
          title: String(addItemTitle.value || "").trim(),
          body: String(addItemBody.value || "").trim()
        });
      }
    }, [
      el("div", { className: "rough-grid" }, [
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.addItemTitle") }),
          addItemTitle
        ]),
        el("label", { className: "field" }, [
          el("span", { className: "field-label", text: L("rough.addItemBody") }),
          addItemBody
        ])
      ]),
      el("div", { className: "btn-row" }, [
        el("button", { type: "submit", className: "btn btn-sm btn-primary", text: L("rough.addItemSubmit") })
      ])
    ]);

    blocks.push(el("div", { className: "card" }, [
      el("h2", { className: "section-title", text: L("rough.todoHeading") }),
      addItemForm,
      el("div", { className: "rough-todo-list" }, todoRows)
    ]));

    // Run History & Result Viewer card (AC 6)
    const runDetailContainer = el("div", {});
    const runButtons = [];

    async function loadRunDetail(seq) {
      for (const b of runButtons) {
        b.classList.toggle("active", b.dataset.seq === String(seq));
      }
      runDetailContainer.replaceChildren(el("div", { className: "empty-state", text: L("common.loading") }));
      const runRes = await apiFetch("/rough-tasks/" + encodeURIComponent(taskID) + "/runs/" + encodeURIComponent(String(seq)));
      if (!runRes.ok || !runRes.data) {
        runDetailContainer.replaceChildren(el("div", { className: "alert alert-error", text: errorMessageFromResp(runRes, "rough.fetchFailed") }));
        return;
      }
      const run = runRes.data.run;
      const output = runRes.data.output || {};
      const changes = runRes.data.changes || {};

      // Accessible tabs (Output / Changes) with hidden="until-found" and beforematch sync
      const tabOutID = "rough-tab-out-" + String(seq);
      const tabChgID = "rough-tab-chg-" + String(seq);
      const tabOut = el("button", {
        type: "button",
        role: "tab",
        id: tabOutID,
        className: "rough-tab",
        "aria-selected": "true",
        focusgroupstart: "",
        text: L("rough.tabOutput")
      });
      const tabChg = el("button", {
        type: "button",
        role: "tab",
        id: tabChgID,
        className: "rough-tab",
        "aria-selected": "false",
        text: L("rough.tabChanges")
      });
      const tabs = [tabOut, tabChg];

      const outInnerChildren = [];
      if (run && run.status === "running" && run.job_id) {
        outInnerChildren.push(navLink("/ui/jobs/" + encodeURIComponent(String(run.job_id)), L("rough.liveLogLink"), "btn btn-sm btn-ghost"));
      }
      if (output.truncated) {
        outInnerChildren.push(el("div", { className: "alert alert-warn", text: L("rough.outputTruncated") }));
      }
      if (output.available && output.text) {
        outInnerChildren.push(el("pre", { className: "log-viewer", text: output.text }));
      } else {
        outInnerChildren.push(el("div", { className: "empty-state", text: L("rough.outputEmpty") }));
      }
      const panelOut = el("div", {
        role: "tabpanel",
        "aria-labelledby": tabOutID,
        tabindex: "0"
      }, [el("div", { className: "rough-tabpanel-inner" }, outInnerChildren)]);

      const chgInnerChildren = [];
      const files = Array.isArray(changes.files) ? changes.files : [];
      if (changes.is_git) {
        const commits = Array.isArray(changes.commits) ? changes.commits : [];
        if (commits.length > 0) {
          chgInnerChildren.push(el("h3", { className: "small muted", text: L("rough.commitsHeading") }));
          chgInnerChildren.push(el("ul", { className: "mono small" }, commits.map(function (c) {
            return el("li", { text: String(c.sha || "").slice(0, 10) + " " + String(c.subject || "") });
          })));
        }
        if (changes.stat) {
          chgInnerChildren.push(el("h3", { className: "small muted", text: L("rough.diffStatHeading") }));
          chgInnerChildren.push(el("pre", { className: "mono small", text: changes.stat }));
        }
        if (changes.diff_truncated) {
          chgInnerChildren.push(el("div", { className: "alert alert-warn", text: L("rough.diffTruncated") }));
        }
        if (changes.diff) {
          const diffLines = String(changes.diff).split("\n").map(function (line) {
            return el("div", { className: "rough-diff-line rough-diff-" + classifyRoughDiffLine(line), text: line });
          });
          chgInnerChildren.push(el("div", { className: "rough-diff" }, diffLines));
        } else if (files.length === 0) {
          chgInnerChildren.push(el("div", { className: "empty-state", text: L("rough.diffEmpty") }));
        }
      } else {
        chgInnerChildren.push(el("h3", { className: "small muted", text: L("rough.filesHeading") }));
        if (files.length === 0) {
          chgInnerChildren.push(el("div", { className: "empty-state", text: L("rough.filesEmpty") }));
        } else {
          const fileViewer = el("div", {}, [el("div", { className: "empty-state", text: L("rough.selectFileHint") })]);
          async function showNonGitFile(f) {
            fileViewer.replaceChildren(el("div", { className: "empty-state", text: L("common.loading") }));
            const fr = await apiFetch(roughRunFileURL(taskID, seq, f.path, false));
            if (!fr.ok || !fr.data) {
              fileViewer.replaceChildren(el("div", { className: "alert alert-error", text: errorMessageFromResp(fr, "rough.fetchFailed") }));
              return;
            }
            const fd = fr.data;
            const viewerKids = [el("div", { className: "mono small", text: fd.path })];
            if (!fd.content_stored) {
              viewerKids.push(el("div", { className: "empty-state", text: L("rough.fileContentUnavailable") }));
            } else if (fd.is_binary) {
              viewerKids.push(el("div", { className: "alert alert-warn", text: L("rough.binaryFileNotice", { bytes: String(fd.size_bytes || 0) }) }));
              viewerKids.push(el("a", {
                href: roughRunFileURL(taskID, seq, fd.path, true),
                className: "btn btn-sm",
                text: L("rough.downloadRaw")
              }));
            } else {
              if (fd.truncated) {
                viewerKids.push(el("div", { className: "alert alert-warn", text: L("rough.fileTruncated") }));
              }
              viewerKids.push(el("pre", { className: "log-viewer", text: fd.content || "" }));
            }
            fileViewer.replaceChildren.apply(fileViewer, viewerKids);
          }
          const fileList = el("div", { className: "rough-file-list" }, files.map(function (f) {
            return el("button", {
              type: "button",
              className: "btn btn-sm btn-ghost rough-run-btn mono",
              text: "[" + f.change_type + "] " + f.path + " (" + String(f.size_bytes || 0) + " B)",
              onClick: function () { void showNonGitFile(f); }
            });
          }));
          chgInnerChildren.push(el("div", { className: "rough-file-split" }, [fileList, fileViewer]));
        }
      }
      const panelChg = el("div", {
        role: "tabpanel",
        "aria-labelledby": tabChgID
      }, [el("div", { className: "rough-tabpanel-inner" }, chgInnerChildren)]);
      panelChg.hidden = "until-found";

      const panels = [panelOut, panelChg];
      function selectTab(idx) {
        tabs.forEach(function (btn, i) {
          const on = i === idx;
          btn.setAttribute("aria-selected", on ? "true" : "false");
          btn.toggleAttribute("focusgroupstart", on);
          if (on) {
            panels[i].hidden = false;
            panels[i].setAttribute("tabindex", "0");
          } else {
            panels[i].hidden = "until-found";
            panels[i].removeAttribute("tabindex");
          }
        });
      }
      tabs.forEach(function (btn, i) {
        btn.addEventListener("click", function () { selectTab(i); });
        btn.addEventListener("keydown", function (ev) {
          if (ev.key === "ArrowRight" || ev.key === "ArrowLeft") {
            ev.preventDefault();
            const next = ev.key === "ArrowRight" ? (i + 1) % tabs.length : (i - 1 + tabs.length) % tabs.length;
            selectTab(next);
            tabs[next].focus();
          }
        });
        panels[i].addEventListener("beforematch", function () { selectTab(i); });
      });

      const tablist = el("div", {
        role: "tablist",
        focusgroup: "tablist nomemory",
        "aria-label": L("rough.tabListLabel"),
        className: "rough-tablist"
      }, tabs);
      runDetailContainer.replaceChildren(tablist, panelOut, panelChg);
    }

    let runsBody;
    if (runs.length === 0) {
      runsBody = el("div", { className: "empty-state", text: L("rough.runsEmpty") });
    } else {
      for (const r of runs) {
        const btn = el("button", {
          type: "button",
          className: "btn btn-sm btn-ghost rough-run-btn",
          dataset: { seq: String(r.seq) },
          text: L("rough.runLabel", { seq: String(r.seq), status: String(r.status || ""), files: String(r.changed_file_count || 0) }),
          onClick: function () { void loadRunDetail(r.seq); }
        });
        runButtons.push(btn);
      }
      runsBody = el("div", { className: "rough-run-layout" }, [
        el("div", { className: "rough-run-list" }, runButtons),
        runDetailContainer
      ]);
    }

    blocks.push(el("div", { className: "card" }, [
      el("h2", { className: "section-title", text: L("rough.runsHeading") }),
      runsBody
    ]));

    dom.app.replaceChildren.apply(dom.app, blocks);
    if (runs.length > 0) {
      await loadRunDetail(runs[0].seq);
    }
  }

  dom.btnToken.addEventListener("click", function () {
    showAuthGate("");
  });

  if (dom.directionSwitch) {
    dom.directionSwitch.addEventListener("click", function (ev) {
      const btn = ev.target && ev.target.closest ? ev.target.closest("[data-set-direction]") : null;
      if (!btn) {
        return;
      }
      applyDirection(btn.getAttribute("data-set-direction"), true);
    });
  }

  if (dom.localeSwitch) {
    dom.localeSwitch.addEventListener("click", function (ev) {
      const btn = ev.target && ev.target.closest ? ev.target.closest("[data-set-locale]") : null;
      if (!btn) {
        return;
      }
      i18n.setLocale(btn.getAttribute("data-set-locale"), true);
    });
  }

  window.addEventListener("storage", function (ev) {
    if (ev && ev.key === i18n.LOCALE_KEY) {
      i18n.setLocale(ev.newValue, false);
    }
    if (ev && ev.key === DIRECTION_KEY) {
      applyDirection(ev.newValue, false);
    }
    if (ev && ev.key === notifyHelper.NOTIFY_KEY) {
      notifyController.reload();
    }
  });

  document.addEventListener("click", function (ev) {
    if (ev.defaultPrevented || ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) {
      return;
    }
    const link = ev.target && ev.target.closest ? ev.target.closest("a[data-nav='true']") : null;
    if (!link) {
      return;
    }
    const href = link.getAttribute("href");
    if (!href || !href.startsWith("/ui")) {
      return;
    }
    ev.preventDefault();
    navigate(href);
  });

  window.addEventListener("popstate", function () {
    clearBanner();
    void renderCurrentRoute();
  });

  // Boot
  // Registered even with notifications off: the app shell cache needs it (docs/15).
  void notificationPresenter.cacheShell();
  window.addEventListener("online", function () { void notificationPresenter.cacheShell(); });
  notifyController.sync();
  if (hasCredentialsConfigured()) {
    void refreshHeaderMeta();
    void renderCurrentRoute();
  } else {
    showAuthGate("");
  }
})();

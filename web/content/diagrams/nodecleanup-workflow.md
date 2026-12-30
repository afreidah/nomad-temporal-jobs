---
title: "Node Cleanup Workflow"
linkTitle: "Node Cleanup"
weight: 30
---

Per-node cleanup orchestration: discover nodes via the Nomad API, read each node's running jobs from the API, then enumerate and remove orphaned directories over SFTP &mdash; with dry-run and grace-period safety. Optionally prunes docker and reclaims the orphaned containerd `moby` image store (store-aware) through their tunneled APIs. **Hover over any step** for implementation details.

<style>

  #ac-tooltip {
    position: fixed; z-index: 9999;
    max-width: 380px; padding: 0.7rem 0.85rem;
    background: #161b22; border: 1px solid #30363d; border-radius: 6px;
    box-shadow: 0 4px 16px rgba(0,0,0,0.4);
    display: none;
  }
  #ac-tooltip a { color: #34d399; text-decoration: none; }
  #ac-tooltip a:hover { text-decoration: underline; }
  #ac-tooltip h3 { color: #34d399; font-size: 0.85rem; margin: 0 0 0.25rem 0; }
  #ac-tooltip .ac-badge {
    display: inline-block; padding: 1px 7px; border-radius: 4px;
    font-size: 0.6rem; font-weight: 600; margin-bottom: 0.4rem; text-transform: uppercase;
  }
  .ac-badge-workflow { background: #7c3aed22; color: #a78bfa; border: 1px solid #a78bfa55; }
  .ac-badge-activity { background: #05966922; color: #34d399; border: 1px solid #34d39955; }
  .ac-badge-decision { background: #0d948822; color: #14b8a6; border: 1px solid #14b8a655; }
  .ac-badge-error { background: #da363322; color: #f85149; border: 1px solid #f8514955; }
  #ac-tooltip p { font-size: 0.75rem; line-height: 1.4; color: #c9d1d9; margin-bottom: 0.35rem; }
  #ac-tooltip code { background: #21262d; padding: 1px 4px; border-radius: 3px; font-size: 0.7rem; color: #34d399; }

  #ac-diagram .node, #ac-diagram .edgePath, #ac-diagram .edgeLabel { transition: opacity 0.15s, filter 0.15s; }
  #ac-diagram svg.highlighting .node, #ac-diagram svg.highlighting .edgePath, #ac-diagram svg.highlighting .edgeLabel { opacity: 0.12; }
  #ac-diagram svg.highlighting .node.highlight, #ac-diagram svg.highlighting .edgePath.highlight, #ac-diagram svg.highlighting .edgeLabel.highlight { opacity: 1; filter: drop-shadow(0 0 6px rgba(52,211,153,0.5)); }
  #ac-diagram .node { cursor: pointer; }
</style>

<div id="ac-diagram"></div>
<div id="ac-tooltip"></div>

<script src="https://cdn.jsdelivr.net/npm/mermaid@11.8.0/dist/mermaid.min.js"></script>
<script>
(function() {
  var diagramSrc = [
    'flowchart TD',
    '    START([Cleanup<br/>Workflow]):::workflow --> DEFAULTS[Apply Config<br/>Defaults]:::workflow',
    '    DEFAULTS --> DISCOVER[Get Nomad<br/>Client Nodes]:::activity',
    '    DISCOVER --> EMPTY{Nodes<br/>Found?}:::decision',
    '    EMPTY -->|none| DONE',
    '    EMPTY -->|yes| LOOP[Process<br/>Next Node]:::workflow',
    '    LOOP --> RUNJOBS[Get Running Jobs<br/>Nomad API]:::activity',
    '    RUNJOBS --> CONNECT[Open SSH/SFTP<br/>to Node]:::activity',
    '    CONNECT --> LIST[List Dirs<br/>via SFTP]:::activity',
    '    LIST --> EXCLUDE{System<br/>Dir?}:::decision',
    '    EXCLUDE -->|yes| SKIP_DIR[Skip<br/>Directory]:::workflow',
    '    EXCLUDE -->|no| RUNNING{Matches<br/>Running Job?}:::decision',
    '    RUNNING -->|active| MORE',
    '    RUNNING -->|no| GRACE{Older Than<br/>Grace Period?}:::decision',
    '    GRACE -->|no| SKIP_DIR',
    '    GRACE -->|yes| DRYRUN{Dry Run<br/>Mode?}:::decision',
    '    DRYRUN -->|dry run| LOG_ONLY[Log Would<br/>Delete]:::workflow',
    '    DRYRUN -->|live| DELETE[Remove Dir<br/>via SFTP]:::activity',
    '    SKIP_DIR --> MORE{More<br/>Dirs?}:::decision',
    '    LOG_ONLY --> MORE',
    '    DELETE --> MORE',
    '    MORE -->|yes| EXCLUDE',
    '    MORE -->|no| DOCKER{Docker<br/>Prune?}:::decision',
    '    DOCKER -->|yes| PRUNE[Docker Prune<br/>Docker API]:::activity',
    '    DOCKER -->|no| CTRD{Containerd<br/>Prune?}:::decision',
    '    PRUNE --> CTRD',
    '    CTRD -->|yes| CTRDPRUNE[Containerd Prune<br/>store-aware]:::activity',
    '    CTRD -->|no| ROOTFS{rootfs<br/>Sweep?}:::decision',
    '    CTRDPRUNE --> ROOTFS',
    '    ROOTFS -->|yes| ROOTFSPRUNE[Rootfs Sweep<br/>SFTP + mounts]:::activity',
    '    ROOTFS -->|no| BUILDX',
    '    ROOTFSPRUNE --> BUILDX{buildx<br/>Volumes?}:::decision',
    '    BUILDX -->|yes| BUILDXPRUNE[Buildx Volume<br/>Prune]:::activity',
    '    BUILDX -->|no| TRACK',
    '    BUILDXPRUNE --> TRACK{Node<br/>Failed?}:::decision',
    '    TRACK -->|yes| FAIL[Track Failed<br/>Node]:::error',
    '    TRACK -->|no| NEXT',
    '    FAIL --> NEXT{More<br/>Nodes?}:::decision',
    '    NEXT -->|yes| LOOP',
    '    NEXT -->|no| REPORT[Report<br/>Totals]:::workflow',
    '    REPORT --> DONE([Workflow<br/>Complete]):::workflow',
    '',
    '    classDef workflow fill:#7c3aed,stroke:#a78bfa,color:#fff,font-weight:bold',
    '    classDef activity fill:#059669,stroke:#34d399,color:#fff',
    '    classDef decision fill:#0d9488,stroke:#14b8a6,color:#fff',
    '    classDef error fill:#da3633,stroke:#f85149,color:#fff'
  ].join('\n');

  mermaid.initialize({
    startOnLoad: false,
    theme: 'base',
    themeVariables: {
      darkMode: true,
      background: '#191c23',
      fontFamily: 'Inter, ui-sans-serif, system-ui, sans-serif',
      fontSize: '14px',
      primaryColor: '#26332f',
      primaryTextColor: '#f8fafc',
      primaryBorderColor: '#2a9d73',
      secondaryColor: '#3a2e20',
      secondaryTextColor: '#e8dfd0',
      secondaryBorderColor: '#c4a35a',
      tertiaryColor: '#20262d',
      tertiaryTextColor: '#e8dfd0',
      tertiaryBorderColor: '#4aaa8a',
      lineColor: '#7f8b86',
      edgeLabelBackground: '#191c23',
      clusterBkg: '#1d2229',
      clusterBorder: '#39443f'
    },
    flowchart: { nodeSpacing: 26, rankSpacing: 38, curve: 'linear', padding: 12, diagramPadding: 16, useMaxWidth: false, htmlLabels: true }
  });

  mermaid.render('cleanup-mermaid-svg', diagramSrc).then(function(result) {
    document.getElementById('ac-diagram').innerHTML = result.svg;
    wireUpInteractivity();
  });

  var nodeInfo = {
    START: {
      title: 'Cleanup Workflow',
      badge: 'workflow', badgeText: 'workflow entry',
      body: '<p>Orchestrates cleanup of orphaned data directories across all Nomad client nodes, run with bounded concurrency (each node is independent).</p><p>Receives <code>CleanupConfig</code> with <code>DataDir</code>, <code>GraceDays</code>, <code>Concurrency</code>, <code>DryRun</code>, and the per-sweep prune flags from the schedule input.</p>'
    },
    DEFAULTS: {
      title: 'Apply Config Defaults',
      badge: 'workflow', badgeText: 'workflow logic',
      body: '<p>Applies default configuration values if not provided:</p><p><code>DataDir</code>: <code>/opt/nomad/data</code><br><code>GraceDays</code>: 7<br><code>Concurrency</code>: 4<br><code>DryRun</code>: true (safe by default)<br><code>DockerPrune</code>: false<br><code>ContainerdPrune</code>: false<br><code>RootfsPrune</code>: false<br><code>BuildxVolumePrune</code>: false</p><p>Configurable via the schedule input in <code>infrastructure/terragrunt</code>.</p>'
    },
    DISCOVER: {
      title: 'Get Nomad Client Nodes',
      badge: 'activity', badgeText: 'activity',
      body: '<p>Queries the Nomad API to list all client nodes with <code>ready</code> status, extracting each node\'s IP address for the SSH connection.</p><p>Returns <code>[]NodeInfo</code>. The worker connects as <code>root</code> on every node, so no per-node user or sudo handling is needed.</p>'
    },
    EMPTY: {
      title: 'Nodes Found?',
      badge: 'decision', badgeText: 'check',
      body: '<p>If no ready nodes are found, the workflow completes immediately. This is unlikely but handled gracefully.</p>'
    },
    LOOP: {
      title: 'Fan Out Over Nodes',
      badge: 'workflow', badgeText: 'bounded fan-out',
      body: '<p>Nodes are cleaned concurrently, bounded by <code>Concurrency</code> (a <code>BufferedChannel</code> semaphore + <code>WaitGroup</code>). Each node is independent &mdash; its own host and daemon &mdash; so wall-clock is the slowest node, not the sum.</p><p>Activity timeout: 10 min start-to-close, 30 min schedule-to-close, 2 min heartbeat per node.</p>'
    },
    RUNJOBS: {
      title: 'Get Running Jobs (Nomad API)',
      badge: 'activity', badgeText: 'activity',
      body: '<p>Reads the node\'s running allocations from the <b>central Nomad API</b> (<code>Nodes().Allocations(node.ID)</code>) and builds the running-job set in Go.</p><p>No script runs on the node and no <code>NOMAD_TOKEN</code> is shipped to it.</p>'
    },
    CONNECT: {
      title: 'Open SSH/SFTP to Node',
      badge: 'activity', badgeText: 'activity',
      body: '<p>Opens one SSH connection (certificate auth with host-CA verification) and an SFTP session over it. The worker connects as <code>root</code> on every node &mdash; the Vault SSH CA issues a root principal the Oracle hosts accept too &mdash; so there is no per-node user or sudo handling.</p>'
    },
    LIST: {
      title: 'List Dirs via SFTP',
      badge: 'activity', badgeText: 'SFTP',
      body: '<p>Lists the immediate subdirectories of the data directory (default: <code>/opt/nomad/data</code>) and their modification times over <b>SFTP</b> (<code>ReadDir</code>) &mdash; no remote shell. The per-directory decisions below all run in Go.</p>'
    },
    EXCLUDE: {
      title: 'System Dir?',
      badge: 'decision', badgeText: 'safety filter',
      body: '<p>System directories are never cleanup candidates and are skipped: <code>alloc</code>, <code>plugins</code>, <code>tmp</code>, <code>server</code>, <code>client</code>.</p>'
    },
    RUNNING: {
      title: 'Matches Running Job?',
      badge: 'decision', badgeText: 'safety filter',
      body: '<p>Checks the directory name (and its task-group-index-stripped form) against the running-job set from the Nomad API. A directory belonging to a running job is kept (active) and never removed.</p>'
    },
    GRACE: {
      title: 'Grace Period Check',
      badge: 'decision', badgeText: 'safety filter',
      body: '<p>Checks each orphaned directory\'s modification time against the grace period (default: 7 days).</p><p>Recently modified directories are skipped even if orphaned &mdash; they may belong to a job that was just stopped and could be restarted.</p>'
    },
    DRYRUN: {
      title: 'Dry Run Mode?',
      badge: 'decision', badgeText: 'safety gate',
      body: '<p>Dry run is <b>enabled by default</b>. In dry-run mode, the script reports what would be deleted without actually removing anything.</p><p>Set <code>DRY_RUN=false</code> on the trigger job to enable live deletion.</p>'
    },
    SKIP_DIR: {
      title: 'Skip Directory',
      badge: 'workflow', badgeText: 'skipped',
      body: '<p>Directory is within the grace period and is skipped. Counted in the <code>Skipped</code> total.</p>'
    },
    LOG_ONLY: {
      title: 'Log Would Delete',
      badge: 'workflow', badgeText: 'dry run',
      body: '<p>In dry-run mode, logs the directory that would be deleted. No actual deletion occurs. Counted in the <code>Orphaned</code> total.</p>'
    },
    DELETE: {
      title: 'Remove Directory',
      badge: 'activity', badgeText: 'destructive',
      body: '<p>Removes the orphaned job data directory and its contents over <b>SFTP</b> (<code>RemoveAll</code>) &mdash; the only destructive operation in the workflow.</p><p>Only runs when <code>DryRun=false</code> and the directory is older than the grace period.</p>'
    },
    MORE: {
      title: 'More Directories?',
      badge: 'decision', badgeText: 'dir loop',
      body: '<p>Continues processing remaining directories on the current node.</p>'
    },
    DOCKER: {
      title: 'Docker Prune?',
      badge: 'decision', badgeText: 'optional',
      body: '<p>If <code>DockerPrune=true</code>, runs Docker system prune after directory cleanup. Disabled by default.</p>'
    },
    PRUNE: {
      title: 'Docker Prune (Docker API)',
      badge: 'activity', badgeText: 'optional activity',
      body: '<p>Prunes unused containers, all unused images, networks, and build cache through the <b>Docker API</b> tunneled over the SSH connection (<code>ContainerPrune</code> + <code>ImagePrune</code> + <code>NetworkPrune</code> + <code>BuildCachePrune</code>) &mdash; not a <code>docker system prune</code> shell command.</p><p>Reports the reclaimed bytes (structured <code>SpaceReclaimed</code>) in <code>DockerSpaceFreed</code>.</p>'
    },
    CTRD: {
      title: 'Containerd Prune?',
      badge: 'decision', badgeText: 'optional',
      body: '<p>If <code>ContainerdPrune=true</code>, reclaims the orphaned containerd <code>moby</code> image store after the docker prune. Disabled by default.</p><p>This is the duplicate copy <code>docker system prune</code> can\'t reach on hosts where docker runs on overlay2 but containerd still holds moby-namespace images.</p>'
    },
    CTRDPRUNE: {
      title: 'Containerd Prune (store-aware)',
      badge: 'activity', badgeText: 'optional activity',
      body: '<p>Reclaims the containerd <code>moby</code> image store through the <b>containerd gRPC API</b> tunneled over the SSH connection &mdash; not a <code>ctr</code> shell command.</p><p><b>Store-aware safety:</b> first reads docker\'s live storage driver via the tunneled Docker API. Unless that driver is <code>overlay2</code> (meaning containerd is NOT docker\'s live image store) it <b>skips</b> rather than risk deleting live images. Otherwise it deletes every moby-namespace image not backing an existing container; the synchronous delete triggers containerd GC of the now-unreferenced content and snapshots. Reclaimed bytes (the drop in the containerd data dir) are reported in <code>ContainerdSpaceFreed</code>.</p>'
    },
    ROOTFS: {
      title: 'Rootfs Sweep?',
      badge: 'decision', badgeText: 'optional',
      body: '<p>If <code>RootfsPrune=true</code>, sweeps orphaned entries under <code>/var/lib/docker/rootfs/overlayfs</code> &mdash; container root filesystems whose container no longer exists, which <code>docker system prune</code> never reaches. With the containerd image store the same directory holds every live container\'s mounted root. A no-op on nodes without that directory. Disabled by default.</p>'
    },
    ROOTFSPRUNE: {
      title: 'Rootfs Sweep (SFTP)',
      badge: 'activity', badgeText: 'optional activity',
      body: '<p>Removes orphaned <code>/var/lib/docker/rootfs/overlayfs</code> entries over <b>SFTP</b> only &mdash; no remote shell.</p><p><b>Container guarded:</b> lists docker\'s container directories (<code>/var/lib/docker/containers</code>) over SFTP and removes only entries with no container of the same ID, so a running or stopped container\'s rootfs is kept. Reclaimed bytes are reported in <code>RootfsSpaceFreed</code>.</p>'
    },
    BUILDX: {
      title: 'Buildx Volumes?',
      badge: 'decision', badgeText: 'optional',
      body: '<p>If <code>BuildxVolumePrune=true</code>, removes dangling buildx builder-state volumes. Disabled by default.</p><p>A docker-container buildx builder keeps its cache in a <code>buildx_buildkit_&lt;builder&gt;_state</code> volume; removing the builder leaves the volume behind (often many GB), and <code>docker system prune</code> never removes volumes.</p>'
    },
    BUILDXPRUNE: {
      title: 'Buildx Volume Prune',
      badge: 'activity', badgeText: 'optional activity',
      body: '<p>Lists dangling volumes (referenced by no container) named <code>buildx_buildkit_*_state</code> through the tunneled <b>Docker volume API</b> and removes them &mdash; never a volume in use, never a blanket volume prune, so no live builder or application data is at risk. Reclaimed bytes are reported in <code>BuildxSpaceFreed</code>.</p>'
    },
    TRACK: {
      title: 'Node Failed?',
      badge: 'decision', badgeText: 'error check',
      body: '<p>Checks if the node\'s cleanup returned an error (SSH/SFTP failure, or a delete that failed). Failed nodes are tracked but do not terminate the workflow.</p>'
    },
    FAIL: {
      title: 'Track Failed Node',
      badge: 'error', badgeText: 'failure tracked',
      body: '<p>Records the node name and error in the failed nodes list. The workflow continues with remaining nodes.</p><p>Failed nodes are reported in the final error message so operators can investigate.</p>'
    },
    NEXT: {
      title: 'More Nodes?',
      badge: 'decision', badgeText: 'node loop',
      body: '<p>Checks if there are remaining nodes to process. If yes, loops back to clean the next node.</p>'
    },
    REPORT: {
      title: 'Report Totals',
      badge: 'workflow', badgeText: 'summary',
      body: '<p>Aggregates cleanup results across all nodes: total scanned, orphaned, deleted, and skipped directories.</p><p>If any nodes failed, returns an error listing the failed node names.</p>'
    },
    DONE: {
      title: 'Workflow Complete',
      badge: 'workflow', badgeText: 'result',
      body: '<p>Returns <code>[]CleanupResult</code> with per-node breakdown.</p><p>If any nodes failed, the workflow returns a non-nil error alongside the partial results.</p>'
    }
  };

  var tooltip = document.getElementById('ac-tooltip');
  var mouseX = 0, mouseY = 0;
  var pinned = false;
  document.addEventListener('mousemove', function(e) {
    mouseX = e.clientX; mouseY = e.clientY;
    if (tooltip.style.display === 'block' && !pinned) positionTooltip();
  });

  function positionTooltip() {
      var pad = 12;
      var w = tooltip.offsetWidth, h = tooltip.offsetHeight;
      var vw = window.innerWidth, vh = window.innerHeight;

      var x = mouseX + pad;
      if (x + w > vw - pad) x = mouseX - w - pad;
      x = Math.max(pad, Math.min(x, vw - w - pad));

      // Prefer below the cursor, and flip above only when above genuinely has
      // more room. Clamping afterwards is what keeps a tall panel on screen: an
      // unclamped flip puts its top edge above the viewport, and a panel taller
      // than the viewport pins to the top and scrolls instead.
      var below = vh - mouseY - pad * 2;
      var above = mouseY - pad * 2;
      var y = (h <= below || below >= above) ? mouseY + pad : mouseY - h - pad;
      y = Math.max(pad, Math.min(y, vh - h - pad));

      tooltip.style.left = x + 'px';
      tooltip.style.top = y + 'px';
    }

  function showInfo(id) {
    var info = nodeInfo[id];
    if (!info) { tooltip.style.display = 'none'; pinned = false; return; }
    tooltip.innerHTML = '<h3>' + info.title + '</h3><span class="ac-badge ac-badge-' + info.badge + '">' + info.badgeText + '</span>' + info.body;
    pinned = false; tooltip.style.display = 'block'; positionTooltip();
    if (tooltip.querySelector('a')) pinned = true;
  }

  var hideTimer = null, hoveringTooltip = false, hoveringNode = false;
  tooltip.addEventListener('mouseenter', function() { hoveringTooltip = true; clearTimeout(hideTimer); });
  tooltip.addEventListener('mouseleave', function() {
    hoveringTooltip = false;
    hideTimer = setTimeout(function() { if (!hoveringNode && !hoveringTooltip) clearInfo(); }, 100);
  });

  function clearInfo() {
    tooltip.style.display = 'none'; pinned = false;
    var svg = document.querySelector('#ac-diagram svg');
    if (svg) { svg.classList.remove('highlighting'); svg.querySelectorAll('.highlight').forEach(function(el) { el.classList.remove('highlight'); }); }
  }

  function wireUpInteractivity() {
    var svg = document.querySelector('#ac-diagram svg');
    if (!svg) return;
    var adj = {}, edgeMap = {};
    svg.querySelectorAll('.edgePath').forEach(function(ep, i) {
      var cls = ep.getAttribute('class') || '';
      var m = cls.match(/LS-(\S+)/), m2 = cls.match(/LE-(\S+)/);
      if (!m || !m2) return;
      var from = m[1], to = m2[1];
      edgeMap[i] = { from: from, to: to, path: ep, label: svg.querySelectorAll('.edgeLabel')[i] };
      (adj[from] = adj[from] || []).push(i);
    });

    function bfs(startId, adjacency, getNext) {
      var visited = new Set([startId]), edges = new Set(), queue = [startId];
      while (queue.length) {
        var cur = queue.shift();
        (adjacency[cur] || []).forEach(function(ei) {
          edges.add(ei);
          var next = getNext(edgeMap[ei]);
          if (!visited.has(next)) { visited.add(next); queue.push(next); }
        });
      }
      return { nodes: visited, edges: edges };
    }

    var radj = {};
    Object.keys(edgeMap).forEach(function(i) {
      var e = edgeMap[i];
      (radj[e.to] = radj[e.to] || []).push(Number(i));
    });

    svg.querySelectorAll('.node').forEach(function(node) {
      var id = node.id.replace(/^flowchart-/, '').replace(/-\d+$/, '');
      node.addEventListener('mouseenter', function() {
        hoveringNode = true; clearTimeout(hideTimer);
        svg.classList.add('highlighting');
        var fwd = bfs(id, adj, function(e) { return e.to; });
        var bwd = bfs(id, radj, function(e) { return e.from; });
        var allNodes = new Set([...fwd.nodes, ...bwd.nodes]);
        var allEdges = new Set([...fwd.edges, ...bwd.edges]);
        svg.querySelectorAll('.node').forEach(function(n) {
          var nid = n.id.replace(/^flowchart-/, '').replace(/-\d+$/, '');
          n.classList.toggle('highlight', allNodes.has(nid));
        });
        Object.keys(edgeMap).forEach(function(i) {
          var hl = allEdges.has(Number(i));
          edgeMap[i].path.classList.toggle('highlight', hl);
          if (edgeMap[i].label) edgeMap[i].label.classList.toggle('highlight', hl);
        });
        showInfo(id);
      });
      node.addEventListener('mouseleave', function() {
        hoveringNode = false;
        hideTimer = setTimeout(function() { if (!hoveringNode && !hoveringTooltip) clearInfo(); }, 100);
      });
    });
  }
})();
</script>

## Legend

| Color | Meaning |
|-------|---------|
| <span style="color:#a78bfa">**Purple**</span> | Workflow logic |
| <span style="color:#34d399">**Emerald**</span> | Activities (I/O operations) |
| <span style="color:#14b8a6">**Teal**</span> | Decision points & safety gates |
| <span style="color:#f85149">**Red**</span> | Error handling |

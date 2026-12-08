# Loom

This platform manages many agentic threads of execution at once, across multiple nodes. It is different from other agentic orchestrators in that the focus is to bring users the entire picture of the fabric, which threads have produced results, paused executing or stuck, and state changes or any errors such as rate limit/ endpoint down errors.

Threads of execution can be agentic scaffold sessions in tmux, or software factory and its protocols at https://github.com/golivax/software-factory .

## Workflow

### Login and Scan
The user should be able to add node IPs to the Loom Head node, which have its pubkey already added to worker nodes authorized_keys, login to each worker via ssh, and upon ssh-ing into the node, it should scan all tmux sessions for attached agent processes under that user (claude, codex, opencode, codeagentcli). Each node will be displayed as a "site", and each "site" will have a tree of sessions on the UI left sidebar.

### Attach and Interact
After the live tmux sessions are attached, the available tmux socket can be forwarded to the Loom Head node to be attached there locally, and the Loom Head can serve a VNC session with Apache Guacamole to have live keyboard control over these tmux sessions across all nodes attached. 
The tmux sessions should be switchable from the webui and work seamlessly with VNC, that is an implementation problem. 
Users can also spawn new agent s

### Monitor and Report
The Loom Head should implement basic monitoring like prometheus to record node cpu/mem/storage usage stats, essentially like ProxmoxVE style machine and resource manager.
The monitor should also list i) a tree of subagents per currently executing agent
ii) a tree of subprocesses spawned by the parent agent process. 

### Scratchpad (Reed)
This is a freeform scratchpad like a jupyter notebook, but will be the most powerful feature of Loom, as a template or playbook to guide the execution of agents. It is not a task kanban board or tracker. It can contain operational notes and executable snippets by user of the WebUI; execution means sending the text as a prompt to a specified attached agent, and there should be an immutable log of when and where the snippet executed, as well as a reference to the session ID/ trajectory log. 

Additionally, there should be a simple chat interface with codex that can directly edit the scratchpad, refine and clarify requirements, and process commands from the user using the webui (such as dispatch the selected snippet to a subset of agents, much like Ansible which can dispatch the same command to select nodes in an inventory)

There user should be able to create many instances of scratchpads created in the webui and edit them live. Each scratchpad can also be set to read-only by agents or read-write by both human and agents, with a toggle on the webui. 

## Philosophy
The framework is to be unopinionated, it only handles connectivity at the raw level (tmux sockets or raw ssh, file access, monitoring) but does not lock you in one way of orchestrating agents; many agent orchestrator frameworks today assume kanban so it's not too flexible. The user should be able to attach directly to any agents' tmux and view artifacts, 

Similar idea for the scratchpad, it is more like a blank canvas. Human users can dump ideas into them, or tell agent to treat it as a read-only workflow to execute instructions like a skill, or set the mode to read-write and let agents use it like a shared memory. 

The webui is to be extremely information + text dense, all UI elements should have nearly 0 padding. For any other data plotting and infographic design, consult this skill's guidelines first to prototype them https://github.com/aref-vc/tufte-claude-skill

## MVP
The MVP should be able to login to the nodes in hosts.yaml, scan agent sessions, and forward their tmux servers to the Loom Head, and the webui should be served where the user can view any attached tmux session on the Loom Head node (either via VNC/ guacamole or a faster web based terminal to interact directly with them via the webui). The Loom Head backend should be written in golang with focus on performance/ low overhead, frontend should be as lightweight as possible.
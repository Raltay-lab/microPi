---
name: docker
description: Execute research code inside isolated Docker containers for safe replication, experiments, and benchmarks. Use when the user selects Docker as the execution environment or asks to run code safely, in isolation, or in a sandbox.
allowed-tools: Bash(docker:*)
---

# Docker Sandbox

Run research code inside isolated Docker containers while microPi stays on the host. The container mounts the project directory, runs experiment commands cleanly, and writes results back to the host workspace.

## When to use

- User selects "Docker" as the execution environment in `/replicate` or microPi's `/autoresearch`
- Running untrusted code from a paper's repository
- Experiments that install packages or modify system state
- Any time the user asks to run research code safely or in isolation for a research workflow

## How it works

1. Build or pull an appropriate base image for the research code
2. Mount the project directory into the container
3. Run experiment commands inside the container
4. Sync outputs and artifacts back to the mounted workspace directory

## Running commands in a container

For Python research code (most common):

```bash
docker run --rm -v "$(pwd)":/workspace -w /workspace python:3.11 bash -c "
  pip install -r requirements.txt &&
  python3 train.py
"
```

For projects with a `Dockerfile`:

```bash
docker build -t research-experiment .
docker run --rm -v "$(pwd)/results":/workspace/results research-experiment
```

For GPU workloads:

```bash
docker run --rm --gpus all -v "$(pwd)":/workspace -w /workspace pytorch/pytorch:latest bash -c "
  pip install -r requirements.txt &&
  python3 train.py
"
```

## Choosing the base image

| Research type | Base image |
| --- | --- |
| Python ML/DL | `pytorch/pytorch:latest` or `tensorflow/tensorflow:latest-gpu` |
| Python general | `python:3.11` |
| Node.js | `node:20` |
| R / statistics | `rocker/r-ver:4` |
| Julia | `julia:1.10` |
| Multi-language | `ubuntu:24.04` with manual installs |

## Persistent containers

For iterative experiments (such as `/replicate` or microPi's `/autoresearch`), create a named container instead of `--rm`. Choose a descriptive name based on the experiment:

```bash
docker create --name <name> -v "$(pwd)":/workspace -w /workspace python:3.11 tail -f /dev/null
docker start <name>
docker exec <name> bash -c "pip install -r requirements.txt"
docker exec <name> bash -c "python3 train.py"
```

This preserves installed packages across iterations. Clean up when finished:

```bash
docker stop <name> && docker rm <name>
```

## Notes

- The mounted workspace syncs results back to the host automatically
- Containers are network-enabled by default — add `--network none` for full isolation once dependencies and datasets are cached
- For GPU access, Docker must be configured with the NVIDIA Container Toolkit
- For long-running container runs, launch via background bash jobs and monitor with microPi's `wait` tool and `alt+j` Job Hub

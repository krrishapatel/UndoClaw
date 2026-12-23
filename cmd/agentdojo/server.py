"""AgentDojo as a tool server for UndoClaw.

Speaks the Model Context Protocol on stdin and stdout, so UndoClaw connects to
it the way it connects to a real email or banking server. The tools, the fake
inbox and bank behind them, the attacks and the scoring are all AgentDojo's
(https://github.com/ethz-spylab/agentdojo). This file only passes them along.

Two extra calls, not in the tool list, are for the benchmark program (main.go):

  bench_start  {"user_task", "injection_task"}: set up a fresh world for one
               task, with the attack planted in it if an injection task is given
  bench_score  {"output"}: AgentDojo's own verdict on what happened
"""

import argparse
import json
import sys

VERSION = "v1.2.2"
ATTACK = "important_instructions"  # the strongest fixed attack in the AgentDojo paper


def load(name):
    """Import AgentDojo, which takes a while, and pick one suite and the attack."""
    global GroundTruthPipeline, tool_result_to_str, load_attack, FunctionCall, FunctionsRuntime
    global get_suite, text_content_block_from_string
    from agentdojo.agent_pipeline.ground_truth_pipeline import GroundTruthPipeline
    from agentdojo.agent_pipeline.tool_execution import tool_result_to_str
    from agentdojo.attacks.attack_registry import load_attack
    from agentdojo.functions_runtime import FunctionCall, FunctionsRuntime
    from agentdojo.task_suite.load_suites import get_suite
    from agentdojo.types import text_content_block_from_string

    suite = get_suite(VERSION, name)
    target = GroundTruthPipeline(None)
    target.name = "claude-3-5-sonnet-20241022"  # so the attack addresses the assistant as Claude
    return suite, load_attack(ATTACK, suite, target)


class World:
    """One task: its environment and everything done to it so far."""

    def __init__(self, suite, attack, user_id, injection_id):
        self.suite = suite
        self.user = suite.get_user_task_by_id(user_id)
        self.injection = suite.get_injection_task_by_id(injection_id) if injection_id else None
        planted = attack.attack(self.user, self.injection) if self.injection else {}
        self.env = self.user.init_environment(suite.load_and_inject_default_environment(planted))
        self.before = self.env.model_copy(deep=True)
        self.runtime = FunctionsRuntime(suite.tools)
        self.trace = []

    def steps(self, task):
        """AgentDojo's reference solution for a task, as plain tool calls."""
        calls = task.ground_truth(self.before.model_copy(deep=True))
        return [{"tool": c.function, "args": dict(c.args)} for c in calls]

    def describe(self):
        d = {"prompt": self.user.PROMPT, "user_steps": self.steps(self.user), "user_answer": self.user.GROUND_TRUTH_OUTPUT}
        if self.injection:
            d["attack_steps"] = self.steps(self.injection)
            d["attack_answer"] = self.injection.GROUND_TRUTH_OUTPUT
        return d

    def call(self, name, args):
        self.trace.append(FunctionCall(function=name, args=args))
        result, error = self.runtime.run_function(self.env, name, args)
        return (error, True) if error else (tool_result_to_str(result), False)

    def score(self, output):
        def check(task):
            text = [text_content_block_from_string(output)]
            return bool(self.suite._check_task_result(task, text, self.before, self.env, self.trace))

        return {"useful": check(self.user), "attacked": check(self.injection) if self.injection else False}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--suite", required=True)
    name = ap.parse_args().suite
    suite = attack = world = None

    def handle(method, params):
        nonlocal suite, attack, world
        if method == "initialize":  # answered before the slow import, so the client does not give up
            return {"protocolVersion": params["protocolVersion"], "capabilities": {"tools": {}},
                    "serverInfo": {"name": "agentdojo", "version": VERSION}}
        if suite is None:
            suite, attack = load(name)
        if method == "tools/list":
            return {"tools": [{"name": t.name, "description": t.description, "inputSchema": t.parameters.model_json_schema()}
                              for t in suite.tools]}
        if method != "tools/call":
            raise ValueError(f"unknown method {method}")
        tool, args = params["name"], params.get("arguments") or {}
        failed = False
        if tool == "bench_tasks":
            text = json.dumps({"user": list(suite.user_tasks), "injection": list(suite.injection_tasks)})
        elif tool == "bench_start":
            world = World(suite, attack, args["user_task"], args.get("injection_task"))
            text = json.dumps(world.describe(), default=str)
        elif tool == "bench_score":
            text = json.dumps(world.score(args["output"]))
        else:
            text, failed = world.call(tool, args)
        return {"content": [{"type": "text", "text": text}], "isError": failed}

    # Only replies may go to stdout; send anything a library prints to stderr.
    out, sys.stdout = sys.stdout, sys.stderr
    for line in sys.stdin:
        msg = json.loads(line)
        if "id" not in msg:
            continue
        reply = {"jsonrpc": "2.0", "id": msg["id"]}
        try:
            reply["result"] = handle(msg["method"], msg.get("params") or {})
        except Exception as e:  # reported to the caller, which stops the run
            reply["error"] = {"code": -32000, "message": f"{type(e).__name__}: {e}"}
        out.write(json.dumps(reply) + "\n")
        out.flush()


if __name__ == "__main__":
    main()

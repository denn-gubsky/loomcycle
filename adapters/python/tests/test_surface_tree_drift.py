"""The surface tree's types (loomcycle/surface_tree.py) against the runtime's
catalog and the docs' own trees.

The runtime's rules are Go code. A Go test asks that code what it takes and
keeps the answers in internal/fluid/testdata/catalog_shape.json: the props,
gestures and bindings of each type, nodes it takes and nodes it refuses. The
package has no type checker among its test tools, so ``fits`` below reads the
TypedDicts and says what one would: a node the runtime takes must fit and one
it refuses must not. A checkout of the adapter alone has no Go tree and skips.
"""

from __future__ import annotations

import json
import re
import sys
import typing
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any, Dict, Iterator, List, Literal, Tuple, Union

import pytest

from loomcycle import surface_tree as st

ROOT = Path(__file__).resolve().parents[3]
SHAPE_FILE = ROOT / "internal/fluid/testdata/catalog_shape.json"

pytestmark = pytest.mark.skipif(not SHAPE_FILE.exists(), reason="no Go tree beside the adapter")


def load_shape() -> Dict[str, Any]:
    shape: Dict[str, Any] = json.loads(SHAPE_FILE.read_text(encoding="utf-8"))
    return shape


def fits(value: Any, hint: Any) -> bool:
    """Whether a type checker would take the literal ``value`` as ``hint``.
    Stricter in two things, as JSON is: a bool is no number, and a string is no
    list."""
    if hint is Any:
        return True
    if hint is st.SurfaceComponent:
        return isinstance(value, dict) and str(value.get("type", "")).startswith("x-")
    origin, args = typing.get_origin(hint), typing.get_args(hint)
    if origin is Union:
        return any(fits(value, a) for a in args)
    if origin is Literal:
        return any(value == a and type(value) is type(a) for a in args)
    if origin is Sequence:
        return isinstance(value, list) and all(fits(v, args[0]) for v in value)
    if origin is Mapping:
        return isinstance(value, dict) and all(fits(v, args[1]) for v in value.values())
    if hasattr(hint, "__total__"):
        fields = hints(hint)
        return (
            isinstance(value, dict)
            and hint.__required_keys__ <= value.keys() <= fields.keys()
            and all(fits(v, fields[k]) for k, v in value.items())
        )
    if hint is float:
        return isinstance(value, (int, float)) and not isinstance(value, bool)
    if hint is int:
        return isinstance(value, int) and not isinstance(value, bool)
    if hint in (str, bool):
        return isinstance(value, hint)
    raise AssertionError(f"surface_tree.py uses a type this test cannot read: {hint!r}")


_hints: Dict[Any, Dict[str, Any]] = {}


def hints(cls: Any) -> Dict[str, Any]:
    if cls not in _hints:
        _hints[cls] = typing.get_type_hints(cls, vars(sys.modules[cls.__module__]))
    return _hints[cls]


def node_types() -> Dict[str, Any]:
    """The union's TypedDicts by their ``type``."""
    found = {}
    for cls in typing.get_args(st.SurfaceNode):
        if cls is not st.SurfaceComponent:
            (name,) = typing.get_args(hints(cls)["type"])
            found[name] = cls
    return found


def beyond_types(probe: Dict[str, Any]) -> bool:
    """What surface_tree.py says in words, a TypedDict having no way to: which
    children a tabs takes, what a custom component does without, the form of a
    visible_to entry and the keys an update may not set."""
    node = probe["node"]
    return (
        node.get("type") == "tabs" and "children" in node
        or str(node.get("type")).startswith("x-")
        or probe["why"] == "stack.visible_to[] has no such word"
        or probe["why"].startswith("an update cannot change ")
    )


def test_types_keys_gestures_and_bindings_are_the_catalogs() -> None:
    shape = load_shape()
    kinds = node_types()
    assert kinds.keys() == shape["types"].keys()
    wrong: List[str] = []

    def same(what: str, got: Any, want: Any) -> None:
        if set(got) != set(want):
            wrong.append(f"{what}: missing {sorted(set(want) - set(got))}, not in the catalog {sorted(set(got) - set(want))}")

    for name, kind in shape["types"].items():
        fields = hints(kinds[name])
        want = {"id", "type", *shape["shared"], *kind["props"]}
        for key, field in (("container", "children"), ("bind", "bind"), ("gestures", "on"), ("from", "from")):
            if kind.get(key):
                want.add(field)
        same(name, fields, want)
        if "on" in fields:
            same(f"{name}.on", hints(fields["on"]), kind.get("gestures", []))
        if "from" in fields:
            same(f"{name}.from", hints(fields["from"]), kind.get("from", []))
    assert wrong == []


def test_types_take_every_node_the_runtime_takes() -> None:
    probes = load_shape()["accept"]
    assert len(probes) > 200
    assert [p for p in probes if not fits(p["node"], st.SurfaceNode)] == []


def test_types_refuse_every_node_the_runtime_refuses_for_its_shape() -> None:
    probes = load_shape()["refuse"]
    assert len(probes) > 200
    assert [p for p in probes if fits(p["node"], st.SurfaceNode) and not beyond_types(p)] == []


def doc_nodes(page: Path) -> Iterator[Tuple[str, Dict[str, Any]]]:
    """The nodes in the JSON examples of a Markdown page."""

    def visit(value: Any) -> Iterator[Tuple[str, Dict[str, Any]]]:
        if isinstance(value, dict):
            if isinstance(value.get("id"), str) and isinstance(value.get("type"), str):
                yield f"{page.name} {value['id']}", value
                return
            value = list(value.values())
        if isinstance(value, list):
            for v in value:
                yield from visit(v)

    for text in re.findall(r"```json\n(.*?)```", page.read_text(encoding="utf-8"), re.S):
        # A block may hold several values, one after the other.
        for form in (text, f"[{text}]", "[" + text.replace("}\n{", "},\n{") + "]"):
            try:
                value = json.loads(form)
            except ValueError:
                continue
            yield from visit(value)
            break


def test_types_take_the_docs_own_trees() -> None:
    pages = sorted((ROOT / "docs/fluidui").glob("*.md")) + [ROOT / "internal/help/builtin/tools/Surface.md"]
    nodes = [n for page in pages for n in doc_nodes(page)]
    assert len(nodes) > 20
    assert [(where, node) for where, node in nodes if not fits(node, st.SurfaceNode)] == []


@pytest.mark.parametrize(
    "node",
    [
        {"id": "a", "type": "headline", "text": "Hi"},
        {"id": "a", "type": "heading", "txt": "Hi"},
        {"type": "heading", "text": "Hi"},
        {"id": "a", "type": "card", "style": "shiny"},
        {"id": "a", "type": "text", "children": []},
        {"id": "a", "type": "button", "on": {"change": {"event": "go"}}},
        {"id": "a", "type": "stat", "from": {"label": "/x"}},
        {"id": "a", "type": "stack", "children": [{"id": "b", "type": "image", "fit": "fill"}]},
    ],
)
def test_types_refuse_a_wrong_tree(node: Dict[str, Any]) -> None:
    assert not fits(node, st.SurfaceNode)

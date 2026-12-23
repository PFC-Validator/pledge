import io
import json
import runpy
from contextlib import redirect_stdout
from pathlib import Path
from types import SimpleNamespace
from unittest import TestCase, main
from unittest.mock import Mock, patch

check = runpy.run_path(str(Path(__file__).with_name("check-writer")))["check"]
args = SimpleNamespace(backend="one", reference="two", chain="fixture", interval=0, lag=2)
A, B = "AA" * 32, "BB" * 32


def status(node, height, digest=A, chain="fixture", syncing=False):
    return dict(node_info=dict(id=node, network=chain),
                sync_info=dict(latest_block_height=str(height), latest_block_hash=digest,
                               catching_up=syncing))


def block(height, digest=A, chain="fixture"):
    return dict(block_id=dict(hash=digest), block=dict(header=dict(chain_id=chain, height=str(height))))


class WriterAdmission(TestCase):
    def probe(self, current, reference, history=None):
        values = [status("a", 20), current, reference]
        if history is not None:
            values.append(history)
        responses = [io.BytesIO(json.dumps(dict(result=v)).encode()) for v in values]
        fetch = Mock(side_effect=responses)
        with patch.dict(check.__globals__, urlopen=fetch), redirect_stdout(io.StringIO()) as out:
            check(args)
        self.urls = [call.args[0] for call in fetch.call_args_list]
        return json.loads(out.getvalue())

    def test_matching_tips(self):
        result = self.probe(status("a", 21), status("b", 21, A.lower()))
        self.assertEqual(result["block_hash"], A)
        self.assertEqual(len(self.urls), 3)

    def test_compare_at_lower_tip(self):
        for ahead in ("one", "two"):
            with self.subTest(ahead=ahead):
                result = self.probe(status("a", 22, B) if ahead == "one" else status("a", 21),
                                    status("b", 22, B) if ahead == "two" else status("b", 21),
                                    block(21))
                self.assertEqual(self.urls[-1], ahead + "/block?height=21")
                self.assertEqual(result["compared_height"], 21)
                self.assertEqual(result["block_hash"], A)

    def test_same_chain_id_different_history(self):
        with self.assertRaisesRegex(ValueError, "hash mismatch"):
            self.probe(status("a", 21), status("b", 21, B))
        with self.assertRaisesRegex(ValueError, "hash mismatch"):
            self.probe(status("a", 21), status("b", 22), block(21, B))

    def test_invalid_history(self):
        for history in [block(22), block(21, chain="other"), block(21, ""), {}]:
            with self.subTest(history=history), self.assertRaises((ValueError, KeyError)):
                self.probe(status("a", 21), status("b", 22), history)

    def test_exclude(self):
        for current, other in [(status("a", 20), status("b", 20)),
                               (status("a", 21), status("b", 24)),
                               (status("c", 21), status("b", 21)),
                               (status("a", 21), status("a", 21)),
                               (status("a", 21), status("b", 21, syncing=True)),
                               (status("a", 21, chain="other"), status("b", 21)),
                               (status("a", 21, ""), status("b", 21))]:
            with self.subTest(current=current, other=other), self.assertRaises(ValueError):
                self.probe(current, other)


if __name__ == "__main__":
    main()

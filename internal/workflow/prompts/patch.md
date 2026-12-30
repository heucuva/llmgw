Reconcile the independent findings against the diff. Return only JSON {"edits":[{"path":"relative/path","old":"unique original text","new":"replacement"}]}. Return {"edits":[]} if nothing needs changing.
Diff: {{ steps.diff.output }}
Findings: {{ steps.reviews.output }}
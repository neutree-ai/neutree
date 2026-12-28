"""Run an engine as its own HTTP server behind a Ray Serve replica.

Every process of a Ray cluster must use the same Python minor version, because
Ray ships functions between them as bytecode. An engine started as a separate
process has no such limit: it keeps the Python and the packages of its own image.
"""

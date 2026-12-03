"""Short SQLite transactions for the incident and turn tables."""

import asyncio
import sqlite3
import uuid
from pathlib import Path


def new_id(prefix):
    return prefix + "_" + uuid.uuid4().hex


class Repository:
    def __init__(self, root):
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self.database = self.root / "workspace.sqlite3"

    def connect(self):
        db = sqlite3.connect(self.database, timeout=10)
        db.row_factory = sqlite3.Row
        db.execute("PRAGMA foreign_keys=ON")
        db.execute("PRAGMA busy_timeout=10000")
        return db

    async def transact(self, fn):
        def run():
            db = self.connect()
            try:
                db.execute("BEGIN IMMEDIATE")
                result = fn(db)
                db.commit()
                return result
            except BaseException:
                db.rollback()
                raise
            finally:
                db.close()
        return await asyncio.to_thread(run)

    async def initialize(self):
        def init(db):
            db.execute("CREATE TABLE IF NOT EXISTS incidents (id TEXT PRIMARY KEY, scope TEXT NOT NULL)")
        await self.transact(init)

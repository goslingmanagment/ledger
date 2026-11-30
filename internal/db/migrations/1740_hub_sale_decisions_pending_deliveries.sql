ALTER TABLE hub_sale_decisions ADD COLUMN pending_deliveries TEXT;
ALTER TABLE hub_sale_decisions ADD COLUMN appealed_persons TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(appealed_persons));

INSERT OR REPLACE INTO schema_docs(tbl, col, description) VALUES
 ('hub_sale_decisions','pending_deliveries','JSON-массив ожидающих доставок решения из ленты хаба; NULL у старого хаба'),
 ('hub_sale_decisions','appealed_persons','JSON-массив кодов людей с открытым спором или апелляцией state=owner по этой продаже');

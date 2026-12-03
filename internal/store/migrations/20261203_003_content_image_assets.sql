-- 图片资产台账：每张生成过的图都登记一条，永不覆盖（客户花钱买的图要能回看/下载）
CREATE TABLE IF NOT EXISTS content_image_assets (
    id            bigserial PRIMARY KEY,
    tenant_id     bigint NOT NULL,
    content_id    bigint,
    form          text   NOT NULL DEFAULT '',
    kind          text   NOT NULL DEFAULT 'image',   -- cover | inline | card | shot | image | poster
    url           text   NOT NULL,
    prompt        text,
    style_code    text,
    color_code    text,
    layout_code   text,
    image_size    text,
    batch_id      text,
    slot_index    int    NOT NULL DEFAULT 0,
    cost_unit     text   NOT NULL DEFAULT 'shot',
    cost_qty      numeric(10,2) NOT NULL DEFAULT 1,
    created_by    bigint,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz,
    deleted_at    timestamptz
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_content_image_assets_url ON content_image_assets (tenant_id, url);
CREATE INDEX IF NOT EXISTS idx_content_image_assets_content ON content_image_assets (tenant_id, content_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_content_image_assets_tenant ON content_image_assets (tenant_id, created_at DESC);

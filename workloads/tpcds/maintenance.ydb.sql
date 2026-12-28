--+ staging
--= s_purchase
CREATE TABLE s_purchase (
    row_id Int64 NOT NULL,
    purc_purchase_id Int64,
    purc_store_id Utf8,
    purc_customer_id Utf8,
    purc_purchase_date Utf8,
    purc_purchase_time Int64,
    purc_register_id Int64,
    purc_clerk_id Int64,
    purc_comment Utf8,
    PRIMARY KEY (row_id)
);

--= s_purchase_lineitem
CREATE TABLE s_purchase_lineitem (
    row_id Int64 NOT NULL,
    plin_purchase_id Int64,
    plin_line_number Int64,
    plin_item_id Utf8,
    plin_promotion_id Utf8,
    plin_quantity Int64,
    plin_sale_price Double,
    plin_coupon_amt Double,
    plin_comment Utf8,
    PRIMARY KEY (row_id)
);

--= s_store_returns
CREATE TABLE s_store_returns (
    row_id Int64 NOT NULL,
    sret_store_id Utf8,
    sret_purchase_id Utf8,
    sret_line_number Int64,
    sret_item_id Utf8,
    sret_customer_id Utf8,
    sret_return_date Utf8,
    sret_return_time Utf8,
    sret_ticket_number Utf8,
    sret_return_qty Int64,
    sret_return_amt Double,
    sret_return_tax Double,
    sret_return_fee Double,
    sret_return_ship_cost Double,
    sret_refunded_cash Double,
    sret_reversed_charge Double,
    sret_store_credit Double,
    sret_reason_id Utf8,
    PRIMARY KEY (row_id)
);

--= s_catalog_order
CREATE TABLE s_catalog_order (
    row_id Int64 NOT NULL,
    cord_order_id Int64,
    cord_bill_customer_id Utf8,
    cord_ship_customer_id Utf8,
    cord_order_date Utf8,
    cord_order_time Int64,
    cord_ship_mode_id Utf8,
    cord_call_center_id Utf8,
    cord_order_comments Utf8,
    PRIMARY KEY (row_id)
);

--= s_catalog_order_lineitem
CREATE TABLE s_catalog_order_lineitem (
    row_id Int64 NOT NULL,
    clin_order_id Int64,
    clin_line_number Int64,
    clin_item_id Utf8,
    clin_promotion_id Utf8,
    clin_quantity Int64,
    clin_sales_price Double,
    clin_coupon_amt Double,
    clin_warehouse_id Utf8,
    clin_ship_date Utf8,
    clin_catalog_number Int64,
    clin_catalog_page_number Int64,
    clin_ship_cost Double,
    PRIMARY KEY (row_id)
);

--= s_catalog_returns
CREATE TABLE s_catalog_returns (
    row_id Int64 NOT NULL,
    cret_call_center_id Utf8,
    cret_order_id Int64,
    cret_line_number Int64,
    cret_item_id Utf8,
    cret_return_customer_id Utf8,
    cret_refund_customer_id Utf8,
    cret_return_date Utf8,
    cret_return_time Utf8,
    cret_return_qty Int64,
    cret_return_amt Double,
    cret_return_tax Double,
    cret_return_fee Double,
    cret_return_ship_cost Double,
    cret_refunded_cash Double,
    cret_reversed_charge Double,
    cret_merchant_credit Double,
    cret_reason_id Utf8,
    cret_shipmode_id Utf8,
    cret_warehouse_id Utf8,
    cret_catalog_page_id Utf8,
    PRIMARY KEY (row_id)
);

--= s_web_order
CREATE TABLE s_web_order (
    row_id Int64 NOT NULL,
    word_order_id Int64,
    word_bill_customer_id Utf8,
    word_ship_customer_id Utf8,
    word_order_date Utf8,
    word_order_time Int64,
    word_ship_mode_id Utf8,
    word_web_site_id Utf8,
    word_order_comments Utf8,
    PRIMARY KEY (row_id)
);

--= s_web_order_lineitem
CREATE TABLE s_web_order_lineitem (
    row_id Int64 NOT NULL,
    wlin_order_id Int64,
    wlin_line_number Int64,
    wlin_item_id Utf8,
    wlin_promotion_id Utf8,
    wlin_quantity Int64,
    wlin_sales_price Double,
    wlin_coupon_amt Double,
    wlin_warehouse_id Utf8,
    wlin_ship_date Utf8,
    wlin_ship_cost Double,
    wlin_web_page_id Utf8,
    PRIMARY KEY (row_id)
);

--= s_web_returns
CREATE TABLE s_web_returns (
    row_id Int64 NOT NULL,
    wret_web_page_id Utf8,
    wret_order_id Int64,
    wret_line_number Int64,
    wret_item_id Utf8,
    wret_return_customer_id Utf8,
    wret_refund_customer_id Utf8,
    wret_return_date Utf8,
    wret_return_time Utf8,
    wret_return_qty Int64,
    wret_return_amt Double,
    wret_return_tax Double,
    wret_return_fee Double,
    wret_return_ship_cost Double,
    wret_refunded_cash Double,
    wret_reversed_charge Double,
    wret_account_credit Double,
    wret_reason_id Utf8,
    PRIMARY KEY (row_id)
);

--= s_inventory
CREATE TABLE s_inventory (
    row_id Int64 NOT NULL,
    invn_warehouse_id Utf8,
    invn_item_id Utf8,
    invn_date Utf8,
    invn_qty_on_hand Int64,
    PRIMARY KEY (row_id)
);

-- Fractional scales can end mid-history. Join the newest loaded revision per
-- business key, even when the last revision already has an end date.
--+ LF_SS
--= rows
SELECT
    date_dim.d_date_sk AS ss_sold_date_sk,
    time_dim.t_time_sk AS ss_sold_time_sk,
    Unwrap(item.i_item_sk) AS ss_item_sk,
    customer.c_customer_sk AS ss_customer_sk,
    customer.c_current_cdemo_sk AS ss_cdemo_sk,
    customer.c_current_hdemo_sk AS ss_hdemo_sk,
    customer.c_current_addr_sk AS ss_addr_sk,
    store.s_store_sk AS ss_store_sk,
    promotion.p_promo_sk AS ss_promo_sk,
    Unwrap(s_purchase.purc_purchase_id) AS ss_ticket_number,
    s_purchase_lineitem.plin_quantity AS ss_quantity,
    item.i_wholesale_cost AS ss_wholesale_cost,
    item.i_current_price AS ss_list_price,
    s_purchase_lineitem.plin_sale_price AS ss_sales_price,
    (item.i_current_price-s_purchase_lineitem.plin_sale_price)*s_purchase_lineitem.plin_quantity AS ss_ext_discount_amt,
    s_purchase_lineitem.plin_sale_price * s_purchase_lineitem.plin_quantity AS ss_ext_sales_price,
    item.i_wholesale_cost * s_purchase_lineitem.plin_quantity AS ss_ext_wholesale_cost,
    item.i_current_price * s_purchase_lineitem.plin_quantity AS ss_ext_list_price,
    item.i_current_price * store.s_tax_precentage AS ss_ext_tax,
    s_purchase_lineitem.plin_coupon_amt AS ss_coupon_amt,
    (s_purchase_lineitem.plin_sale_price * s_purchase_lineitem.plin_quantity)-s_purchase_lineitem.plin_coupon_amt AS ss_net_paid,
    ((s_purchase_lineitem.plin_sale_price * s_purchase_lineitem.plin_quantity)-s_purchase_lineitem.plin_coupon_amt)*(1+store.s_tax_precentage) AS ss_net_paid_inc_tax,
    ((s_purchase_lineitem.plin_sale_price * s_purchase_lineitem.plin_quantity)-s_purchase_lineitem.plin_coupon_amt)-(s_purchase_lineitem.plin_quantity*item.i_wholesale_cost) AS ss_net_profit
FROM s_purchase
LEFT JOIN customer ON (s_purchase.purc_customer_id = customer.c_customer_id)
LEFT JOIN (SELECT s_store_id, MAX(s_store_sk) AS s_store_sk,
                  MAX_BY(s_tax_precentage, s_store_sk) AS s_tax_precentage
           FROM store GROUP BY s_store_id) AS store ON (s_purchase.purc_store_id = store.s_store_id)
LEFT JOIN date_dim ON (s_purchase.purc_purchase_date = date_dim.d_date)
LEFT JOIN time_dim ON (s_purchase.purc_purchase_time = time_dim.t_time)
JOIN s_purchase_lineitem ON (s_purchase.purc_purchase_id = s_purchase_lineitem.plin_purchase_id)
LEFT JOIN promotion ON s_purchase_lineitem.plin_promotion_id = promotion.p_promo_id
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk,
                  MAX_BY(i_current_price, i_item_sk) AS i_current_price,
                  MAX_BY(i_wholesale_cost, i_item_sk) AS i_wholesale_cost
           FROM item GROUP BY i_item_id) AS item ON s_purchase_lineitem.plin_item_id = item.i_item_id;

--+ LF_SR
--= rows
SELECT
    date_dim.d_date_sk AS sr_returned_date_sk,
    time_dim.t_time_sk AS sr_return_time_sk,
    Unwrap(item.i_item_sk) AS sr_item_sk,
    customer.c_customer_sk AS sr_customer_sk,
    customer.c_current_cdemo_sk AS sr_cdemo_sk,
    customer.c_current_hdemo_sk AS sr_hdemo_sk,
    customer.c_current_addr_sk AS sr_addr_sk,
    store.s_store_sk AS sr_store_sk,
    reason.r_reason_sk AS sr_reason_sk,
    Unwrap(CAST(s_store_returns.sret_ticket_number AS Int64)) AS sr_ticket_number,
    s_store_returns.sret_return_qty AS sr_return_quantity,
    s_store_returns.sret_return_amt AS sr_return_amt,
    s_store_returns.sret_return_tax AS sr_return_tax,
    s_store_returns.sret_return_amt + s_store_returns.sret_return_tax AS sr_return_amt_inc_tax,
    s_store_returns.sret_return_fee AS sr_fee,
    s_store_returns.sret_return_ship_cost AS sr_return_ship_cost,
    s_store_returns.sret_refunded_cash AS sr_refunded_cash,
    s_store_returns.sret_reversed_charge AS sr_reversed_charge,
    s_store_returns.sret_store_credit AS sr_store_credit,
    s_store_returns.sret_return_amt+s_store_returns.sret_return_tax+s_store_returns.sret_return_fee -s_store_returns.sret_refunded_cash-s_store_returns.sret_reversed_charge-s_store_returns.sret_store_credit AS sr_net_loss
FROM s_store_returns
LEFT JOIN date_dim
ON (s_store_returns.sret_return_date = date_dim.d_date)
LEFT JOIN time_dim ON (
    CAST(Unicode::Substring(s_store_returns.sret_return_time, 0u, 2u) AS Int64) * 3600 +
    CAST(Unicode::Substring(s_store_returns.sret_return_time, 3u, 2u) AS Int64) * 60 +
    CAST(Unicode::Substring(s_store_returns.sret_return_time, 6u, 2u) AS Int64) = time_dim.t_time)
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk
           FROM item GROUP BY i_item_id) AS item ON (s_store_returns.sret_item_id = item.i_item_id)
LEFT JOIN customer ON (s_store_returns.sret_customer_id = customer.c_customer_id)
LEFT JOIN (SELECT s_store_id, MAX(s_store_sk) AS s_store_sk,
                  MAX_BY(s_tax_precentage, s_store_sk) AS s_tax_precentage
           FROM store GROUP BY s_store_id) AS store ON (s_store_returns.sret_store_id = store.s_store_id)
LEFT JOIN reason ON (s_store_returns.sret_reason_id = reason.r_reason_id);

--+ LF_WS
--= rows
SELECT
    d1.d_date_sk AS ws_sold_date_sk,
    time_dim.t_time_sk AS ws_sold_time_sk,
    d2.d_date_sk AS ws_ship_date_sk,
    Unwrap(item.i_item_sk) AS ws_item_sk,
    c1.c_customer_sk AS ws_bill_customer_sk,
    c1.c_current_cdemo_sk AS ws_bill_cdemo_sk,
    c1.c_current_hdemo_sk AS ws_bill_hdemo_sk,
    c1.c_current_addr_sk AS ws_bill_addr_sk,
    c2.c_customer_sk AS ws_ship_customer_sk,
    c2.c_current_cdemo_sk AS ws_ship_cdemo_sk,
    c2.c_current_hdemo_sk AS ws_ship_hdemo_sk,
    c2.c_current_addr_sk AS ws_ship_addr_sk,
    web_page.wp_web_page_sk AS ws_web_page_sk,
    web_site.web_site_sk AS ws_web_site_sk,
    ship_mode.sm_ship_mode_sk AS ws_ship_mode_sk,
    warehouse.w_warehouse_sk AS ws_warehouse_sk,
    promotion.p_promo_sk AS ws_promo_sk,
    Unwrap(s_web_order.word_order_id) AS ws_order_number,
    s_web_order_lineitem.wlin_quantity AS ws_quantity,
    item.i_wholesale_cost AS ws_wholesale_cost,
    item.i_current_price AS ws_list_price,
    s_web_order_lineitem.wlin_sales_price AS ws_sales_price,
    (item.i_current_price-s_web_order_lineitem.wlin_sales_price)*s_web_order_lineitem.wlin_quantity AS ws_ext_discount_amt,
    s_web_order_lineitem.wlin_sales_price * s_web_order_lineitem.wlin_quantity AS ws_ext_sales_price,
    item.i_wholesale_cost * s_web_order_lineitem.wlin_quantity AS ws_ext_wholesale_cost,
    item.i_current_price * s_web_order_lineitem.wlin_quantity AS ws_ext_list_price,
    item.i_current_price * web_site.web_tax_percentage AS ws_ext_tax,
    s_web_order_lineitem.wlin_coupon_amt AS ws_coupon_amt,
    s_web_order_lineitem.wlin_ship_cost * s_web_order_lineitem.wlin_quantity AS ws_ext_ship_cost,
    (s_web_order_lineitem.wlin_sales_price * s_web_order_lineitem.wlin_quantity)-s_web_order_lineitem.wlin_coupon_amt AS ws_net_paid,
    ((s_web_order_lineitem.wlin_sales_price * s_web_order_lineitem.wlin_quantity)-s_web_order_lineitem.wlin_coupon_amt)*(1+web_site.web_tax_percentage) AS ws_net_paid_inc_tax,
    ((s_web_order_lineitem.wlin_sales_price * s_web_order_lineitem.wlin_quantity)-s_web_order_lineitem.wlin_coupon_amt) + (s_web_order_lineitem.wlin_ship_cost * s_web_order_lineitem.wlin_quantity) AS ws_net_paid_inc_ship,
    (s_web_order_lineitem.wlin_sales_price * s_web_order_lineitem.wlin_quantity)-s_web_order_lineitem.wlin_coupon_amt + (s_web_order_lineitem.wlin_ship_cost * s_web_order_lineitem.wlin_quantity) + item.i_current_price * web_site.web_tax_percentage AS ws_net_paid_inc_ship_tax,
    ((s_web_order_lineitem.wlin_sales_price * s_web_order_lineitem.wlin_quantity)-s_web_order_lineitem.wlin_coupon_amt)-(item.i_wholesale_cost * s_web_order_lineitem.wlin_quantity) AS ws_net_profit
FROM s_web_order
LEFT JOIN date_dim d1 ON (s_web_order.word_order_date = d1.d_date)
LEFT JOIN time_dim ON (s_web_order.word_order_time = time_dim.t_time)
LEFT JOIN customer c1 ON (s_web_order.word_bill_customer_id = c1.c_customer_id)
LEFT JOIN customer c2 ON (s_web_order.word_ship_customer_id = c2.c_customer_id)
LEFT JOIN (SELECT web_site_id, MAX(web_site_sk) AS web_site_sk,
                  MAX_BY(web_tax_percentage, web_site_sk) AS web_tax_percentage
           FROM web_site GROUP BY web_site_id) AS web_site ON (s_web_order.word_web_site_id = web_site.web_site_id)
LEFT JOIN ship_mode ON (s_web_order.word_ship_mode_id = ship_mode.sm_ship_mode_id)
JOIN s_web_order_lineitem ON (s_web_order.word_order_id = s_web_order_lineitem.wlin_order_id)
LEFT JOIN date_dim d2 ON (s_web_order_lineitem.wlin_ship_date = d2.d_date)
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk,
                  MAX_BY(i_current_price, i_item_sk) AS i_current_price,
                  MAX_BY(i_wholesale_cost, i_item_sk) AS i_wholesale_cost
           FROM item GROUP BY i_item_id) AS item ON (s_web_order_lineitem.wlin_item_id = item.i_item_id)
LEFT JOIN (SELECT wp_web_page_id, MAX(wp_web_page_sk) AS wp_web_page_sk
           FROM web_page GROUP BY wp_web_page_id) AS web_page ON (s_web_order_lineitem.wlin_web_page_id = web_page.wp_web_page_id)
LEFT JOIN warehouse ON (s_web_order_lineitem.wlin_warehouse_id = warehouse.w_warehouse_id)
LEFT JOIN promotion ON (s_web_order_lineitem.wlin_promotion_id = promotion.p_promo_id);

--+ LF_WR
--= rows
SELECT
    date_dim.d_date_sk AS wr_returned_date_sk,
    time_dim.t_time_sk AS wr_returned_time_sk,
    Unwrap(item.i_item_sk) AS wr_item_sk,
    c1.c_customer_sk AS wr_refunded_customer_sk,
    c1.c_current_cdemo_sk AS wr_refunded_cdemo_sk,
    c1.c_current_hdemo_sk AS wr_refunded_hdemo_sk,
    c1.c_current_addr_sk AS wr_refunded_addr_sk,
    c2.c_customer_sk AS wr_returning_customer_sk,
    c2.c_current_cdemo_sk AS wr_returning_cdemo_sk,
    c2.c_current_hdemo_sk AS wr_returning_hdemo_sk,
    c2.c_current_addr_sk AS wr_returning_addr_sk,
    web_sales.ws_web_page_sk AS wr_web_page_sk,
    reason.r_reason_sk AS wr_reason_sk,
    Unwrap(s_web_returns.wret_order_id) AS wr_order_number,
    s_web_returns.wret_return_qty AS wr_return_quantity,
    s_web_returns.wret_return_amt AS wr_return_amt,
    s_web_returns.wret_return_tax AS wr_return_tax,
    s_web_returns.wret_return_amt + s_web_returns.wret_return_tax AS wr_return_amt_inc_tax,
    s_web_returns.wret_return_fee AS wr_fee,
    s_web_returns.wret_return_ship_cost AS wr_return_ship_cost,
    s_web_returns.wret_refunded_cash AS wr_refunded_cash,
    s_web_returns.wret_reversed_charge AS wr_reversed_charge,
    s_web_returns.wret_account_credit AS wr_account_credit,
    s_web_returns.wret_return_amt+s_web_returns.wret_return_tax+s_web_returns.wret_return_fee -s_web_returns.wret_refunded_cash-s_web_returns.wret_reversed_charge-s_web_returns.wret_account_credit AS wr_net_loss
FROM s_web_returns LEFT JOIN date_dim ON (s_web_returns.wret_return_date = date_dim.d_date)
LEFT JOIN time_dim ON (
    CAST(Unicode::Substring(s_web_returns.wret_return_time, 0u, 2u) AS Int64) * 3600 +
    CAST(Unicode::Substring(s_web_returns.wret_return_time, 3u, 2u) AS Int64) * 60 +
    CAST(Unicode::Substring(s_web_returns.wret_return_time, 6u, 2u) AS Int64) = time_dim.t_time)
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk
           FROM item GROUP BY i_item_id) AS item ON (s_web_returns.wret_item_id = item.i_item_id)
LEFT JOIN customer c1 ON (s_web_returns.wret_return_customer_id = c1.c_customer_id)
LEFT JOIN customer c2 ON (s_web_returns.wret_refund_customer_id = c2.c_customer_id)
LEFT JOIN reason ON (s_web_returns.wret_reason_id = reason.r_reason_id)
-- The return file carries the site ID, not the page of the original sale.
LEFT JOIN web_sales ON s_web_returns.wret_order_id = web_sales.ws_order_number
                   AND item.i_item_sk = web_sales.ws_item_sk;

--+ LF_CS
--= rows
SELECT
    d1.d_date_sk AS cs_sold_date_sk,
    time_dim.t_time_sk AS cs_sold_time_sk,
    d2.d_date_sk AS cs_ship_date_sk,
    c1.c_customer_sk AS cs_bill_customer_sk,
    c1.c_current_cdemo_sk AS cs_bill_cdemo_sk,
    c1.c_current_hdemo_sk AS cs_bill_hdemo_sk,
    c1.c_current_addr_sk AS cs_bill_addr_sk,
    c2.c_customer_sk AS cs_ship_customer_sk,
    c2.c_current_cdemo_sk AS cs_ship_cdemo_sk,
    c2.c_current_hdemo_sk AS cs_ship_hdemo_sk,
    c2.c_current_addr_sk AS cs_ship_addr_sk,
    call_center.cc_call_center_sk AS cs_call_center_sk,
    catalog_page.cp_catalog_page_sk AS cs_catalog_page_sk,
    ship_mode.sm_ship_mode_sk AS cs_ship_mode_sk,
    warehouse.w_warehouse_sk AS cs_warehouse_sk,
    Unwrap(item.i_item_sk) AS cs_item_sk,
    promotion.p_promo_sk AS cs_promo_sk,
    Unwrap(s_catalog_order.cord_order_id) AS cs_order_number,
    s_catalog_order_lineitem.clin_quantity AS cs_quantity,
    item.i_wholesale_cost AS cs_wholesale_cost,
    item.i_current_price AS cs_list_price,
    s_catalog_order_lineitem.clin_sales_price AS cs_sales_price,
    (item.i_current_price-s_catalog_order_lineitem.clin_sales_price)*s_catalog_order_lineitem.clin_quantity AS cs_ext_discount_amt,
    s_catalog_order_lineitem.clin_sales_price * s_catalog_order_lineitem.clin_quantity AS cs_ext_sales_price,
    item.i_wholesale_cost * s_catalog_order_lineitem.clin_quantity AS cs_ext_wholesale_cost,
    item.i_current_price * s_catalog_order_lineitem.clin_quantity AS cs_ext_list_price,
    item.i_current_price * call_center.cc_tax_percentage AS cs_ext_tax,
    s_catalog_order_lineitem.clin_coupon_amt AS cs_coupon_amt,
    s_catalog_order_lineitem.clin_ship_cost * s_catalog_order_lineitem.clin_quantity AS cs_ext_ship_cost,
    (s_catalog_order_lineitem.clin_sales_price * s_catalog_order_lineitem.clin_quantity)-s_catalog_order_lineitem.clin_coupon_amt AS cs_net_paid,
    ((s_catalog_order_lineitem.clin_sales_price * s_catalog_order_lineitem.clin_quantity)-s_catalog_order_lineitem.clin_coupon_amt)*(1+call_center.cc_tax_percentage) AS cs_net_paid_inc_tax,
    (s_catalog_order_lineitem.clin_sales_price * s_catalog_order_lineitem.clin_quantity)-s_catalog_order_lineitem.clin_coupon_amt + (s_catalog_order_lineitem.clin_ship_cost * s_catalog_order_lineitem.clin_quantity) AS cs_net_paid_inc_ship,
    (s_catalog_order_lineitem.clin_sales_price * s_catalog_order_lineitem.clin_quantity)-s_catalog_order_lineitem.clin_coupon_amt + (s_catalog_order_lineitem.clin_ship_cost * s_catalog_order_lineitem.clin_quantity) + item.i_current_price * call_center.cc_tax_percentage AS cs_net_paid_inc_ship_tax,
    ((s_catalog_order_lineitem.clin_sales_price * s_catalog_order_lineitem.clin_quantity)-s_catalog_order_lineitem.clin_coupon_amt)-(s_catalog_order_lineitem.clin_quantity*item.i_wholesale_cost) AS cs_net_profit
FROM s_catalog_order
LEFT JOIN date_dim d1 ON
(s_catalog_order.cord_order_date = d1.d_date)
LEFT JOIN time_dim ON (s_catalog_order.cord_order_time = time_dim.t_time)
LEFT JOIN customer c1 ON (s_catalog_order.cord_bill_customer_id = c1.c_customer_id)
LEFT JOIN customer c2 ON (s_catalog_order.cord_ship_customer_id = c2.c_customer_id)
LEFT JOIN (SELECT cc_call_center_id, MAX(cc_call_center_sk) AS cc_call_center_sk,
                  MAX_BY(cc_tax_percentage, cc_call_center_sk) AS cc_tax_percentage
           FROM call_center GROUP BY cc_call_center_id) AS call_center ON (s_catalog_order.cord_call_center_id = call_center.cc_call_center_id)
LEFT JOIN ship_mode ON (s_catalog_order.cord_ship_mode_id = ship_mode.sm_ship_mode_id)
JOIN s_catalog_order_lineitem ON (s_catalog_order.cord_order_id = s_catalog_order_lineitem.clin_order_id)
LEFT JOIN date_dim d2 ON
(s_catalog_order_lineitem.clin_ship_date = d2.d_date)
-- The generator emits the global page key, not the number within a catalog.
LEFT JOIN catalog_page ON s_catalog_order_lineitem.clin_catalog_page_number = catalog_page.cp_catalog_page_sk
LEFT JOIN warehouse ON (s_catalog_order_lineitem.clin_warehouse_id = warehouse.w_warehouse_id)
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk,
                  MAX_BY(i_current_price, i_item_sk) AS i_current_price,
                  MAX_BY(i_wholesale_cost, i_item_sk) AS i_wholesale_cost
           FROM item GROUP BY i_item_id) AS item ON (s_catalog_order_lineitem.clin_item_id = item.i_item_id)
LEFT JOIN promotion ON (s_catalog_order_lineitem.clin_promotion_id = promotion.p_promo_id);

--+ LF_CR
--= rows
SELECT
    date_dim.d_date_sk AS cr_returned_date_sk,
    time_dim.t_time_sk AS cr_returned_time_sk,
    Unwrap(item.i_item_sk) AS cr_item_sk,
    c1.c_customer_sk AS cr_refunded_customer_sk,
    c1.c_current_cdemo_sk AS cr_refunded_cdemo_sk,
    c1.c_current_hdemo_sk AS cr_refunded_hdemo_sk,
    c1.c_current_addr_sk AS cr_refunded_addr_sk,
    c2.c_customer_sk AS cr_returning_customer_sk,
    c2.c_current_cdemo_sk AS cr_returning_cdemo_sk,
    c2.c_current_hdemo_sk AS cr_returning_hdemo_sk,
    c2.c_current_addr_sk AS cr_returning_addr_sk,
    call_center.cc_call_center_sk AS cr_call_center_sk,
    catalog_page.cp_catalog_page_sk AS cr_catalog_page_sk,
    ship_mode.sm_ship_mode_sk AS cr_ship_mode_sk,
    warehouse.w_warehouse_sk AS cr_warehouse_sk,
    reason.r_reason_sk AS cr_reason_sk,
    Unwrap(s_catalog_returns.cret_order_id) AS cr_order_number,
    s_catalog_returns.cret_return_qty AS cr_return_quantity,
    s_catalog_returns.cret_return_amt AS cr_return_amount,
    s_catalog_returns.cret_return_tax AS cr_return_tax,
    s_catalog_returns.cret_return_amt + s_catalog_returns.cret_return_tax AS cr_return_amt_inc_tax,
    s_catalog_returns.cret_return_fee AS cr_fee,
    s_catalog_returns.cret_return_ship_cost AS cr_return_ship_cost,
    s_catalog_returns.cret_refunded_cash AS cr_refunded_cash,
    s_catalog_returns.cret_reversed_charge AS cr_reversed_charge,
    s_catalog_returns.cret_merchant_credit AS cr_store_credit,
    s_catalog_returns.cret_return_amt+s_catalog_returns.cret_return_tax+s_catalog_returns.cret_return_fee -s_catalog_returns.cret_refunded_cash-s_catalog_returns.cret_reversed_charge-s_catalog_returns.cret_merchant_credit AS cr_net_loss
FROM s_catalog_returns
LEFT JOIN date_dim
ON (s_catalog_returns.cret_return_date = date_dim.d_date)
LEFT JOIN time_dim ON (
    CAST(Unicode::Substring(s_catalog_returns.cret_return_time, 0u, 2u) AS Int64) * 3600 +
    CAST(Unicode::Substring(s_catalog_returns.cret_return_time, 3u, 2u) AS Int64) * 60 +
    CAST(Unicode::Substring(s_catalog_returns.cret_return_time, 6u, 2u) AS Int64) = time_dim.t_time)
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk
           FROM item GROUP BY i_item_id) AS item ON (s_catalog_returns.cret_item_id = item.i_item_id)
LEFT JOIN customer c1 ON (s_catalog_returns.cret_return_customer_id = c1.c_customer_id)
LEFT JOIN customer c2 ON (s_catalog_returns.cret_refund_customer_id = c2.c_customer_id)
LEFT JOIN reason ON (s_catalog_returns.cret_reason_id = reason.r_reason_id)
LEFT JOIN (SELECT cc_call_center_id, MAX(cc_call_center_sk) AS cc_call_center_sk,
                  MAX_BY(cc_tax_percentage, cc_call_center_sk) AS cc_tax_percentage
           FROM call_center GROUP BY cc_call_center_id) AS call_center ON (s_catalog_returns.cret_call_center_id = call_center.cc_call_center_id)
LEFT JOIN catalog_page ON (s_catalog_returns.cret_catalog_page_id = catalog_page.cp_catalog_page_id)
LEFT JOIN ship_mode ON (s_catalog_returns.cret_shipmode_id = ship_mode.sm_ship_mode_id)
LEFT JOIN warehouse ON (s_catalog_returns.cret_warehouse_id = warehouse.w_warehouse_id);

--+ LF_I
--= rows
SELECT
    Unwrap(date_dim.d_date_sk) AS inv_date_sk,
    Unwrap(item.i_item_sk) AS inv_item_sk,
    Unwrap(warehouse.w_warehouse_sk) AS inv_warehouse_sk,
    s_inventory.invn_qty_on_hand AS inv_quantity_on_hand
FROM s_inventory
LEFT JOIN warehouse ON (s_inventory.invn_warehouse_id=warehouse.w_warehouse_id)
LEFT JOIN (SELECT i_item_id, MAX(i_item_sk) AS i_item_sk
           FROM item GROUP BY i_item_id) AS item ON (s_inventory.invn_item_id=item.i_item_id)
LEFT JOIN date_dim ON (date_dim.d_date=s_inventory.invn_date);

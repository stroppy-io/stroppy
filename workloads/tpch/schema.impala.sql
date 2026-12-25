-- TPC-H schema for Apache Impala external Iceberg tables.
-- Tables are created and loaded by tpch/s3; this file only registers them
-- against the REST catalog configured as tpch_rest in hive-site.xml.

--+ drop_schema
--= drop_region
DROP TABLE IF EXISTS region;
--= drop_nation
DROP TABLE IF EXISTS nation;
--= drop_part
DROP TABLE IF EXISTS part;
--= drop_supplier
DROP TABLE IF EXISTS supplier;
--= drop_partsupp
DROP TABLE IF EXISTS partsupp;
--= drop_customer
DROP TABLE IF EXISTS customer;
--= drop_orders
DROP TABLE IF EXISTS orders;
--= drop_lineitem
DROP TABLE IF EXISTS lineitem;

--+ create_schema
--= region
CREATE EXTERNAL TABLE IF NOT EXISTS region (
    r_regionkey INT,
    r_name STRING,
    r_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.region');

--= nation
CREATE EXTERNAL TABLE IF NOT EXISTS nation (
    n_nationkey INT,
    n_name STRING,
    n_regionkey INT,
    n_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.nation');

--= part
CREATE EXTERNAL TABLE IF NOT EXISTS part (
    p_partkey BIGINT,
    p_name STRING,
    p_mfgr STRING,
    p_brand STRING,
    p_type STRING,
    p_size INT,
    p_container STRING,
    p_retailprice DECIMAL(12,2),
    p_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.part');

--= supplier
CREATE EXTERNAL TABLE IF NOT EXISTS supplier (
    s_suppkey INT,
    s_name STRING,
    s_address STRING,
    s_nationkey INT,
    s_phone STRING,
    s_acctbal DECIMAL(12,2),
    s_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.supplier');

--= partsupp
CREATE EXTERNAL TABLE IF NOT EXISTS partsupp (
    ps_partkey BIGINT,
    ps_suppkey INT,
    ps_availqty INT,
    ps_supplycost DECIMAL(12,2),
    ps_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.partsupp');

--= customer
CREATE EXTERNAL TABLE IF NOT EXISTS customer (
    c_custkey INT,
    c_name STRING,
    c_address STRING,
    c_nationkey INT,
    c_phone STRING,
    c_acctbal DECIMAL(12,2),
    c_mktsegment STRING,
    c_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.customer');

--= orders
CREATE EXTERNAL TABLE IF NOT EXISTS orders (
    o_orderkey BIGINT,
    o_custkey INT,
    o_orderstatus STRING,
    o_totalprice DECIMAL(12,2),
    o_orderdate DATE,
    o_orderpriority STRING,
    o_clerk STRING,
    o_shippriority INT,
    o_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.orders');

--= lineitem
CREATE EXTERNAL TABLE IF NOT EXISTS lineitem (
    l_orderkey BIGINT,
    l_partkey BIGINT,
    l_suppkey INT,
    l_linenumber INT,
    l_quantity DECIMAL(12,2),
    l_extendedprice DECIMAL(12,2),
    l_discount DECIMAL(12,2),
    l_tax DECIMAL(12,2),
    l_returnflag STRING,
    l_linestatus STRING,
    l_shipdate DATE,
    l_commitdate DATE,
    l_receiptdate DATE,
    l_shipinstruct STRING,
    l_shipmode STRING,
    l_comment STRING
) STORED AS ICEBERG TBLPROPERTIES ('iceberg.catalog'='tpch_rest',
    'iceberg.table_identifier'='tpch.lineitem');

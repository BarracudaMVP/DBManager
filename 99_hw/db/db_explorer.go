package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

type dbExplorer struct {
	db         *sql.DB
	tableNames []string
	tables     map[string]dbTable
}

type dbTable struct {
	identifier string
	columns    []dbColumn
	primaryKey dbColumn
	selectSQL  string
}

type dbColumn struct {
	name          string
	identifier    string
	kind          dbColumnKind
	unsigned      bool
	nullable      bool
	hasDefault    bool
	autoIncrement bool
	generated     bool
}

type dbColumnKind int

const (
	columnString dbColumnKind = iota
	columnInteger
	columnFloat
)

type dbRecord map[string]any

type dbRequestError struct {
	status  int
	message string
}

func (e dbRequestError) Error() string { return e.message }

func NewDBExplorer(db *sql.DB) (http.Handler, error) {
	names, err := loadTableNames(db)
	if err != nil {
		return nil, fmt.Errorf("load tables: %w", err)
	}
	explorer := dbExplorer{db: db, tableNames: names, tables: make(map[string]dbTable, len(names))}
	for _, name := range names {
		table, err := loadTable(db, name)
		if err != nil {
			return nil, fmt.Errorf("load columns for %q: %w", name, err)
		}
		explorer.tables[name] = table
	}
	return http.HandlerFunc(explorer.serveHTTP), nil
}

func loadTableNames(db *sql.DB) ([]string, error) {
	rows, err := db.Query("SHOW TABLES")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, rows.Err()
}

func loadTable(db *sql.DB, name string) (dbTable, error) {
	table := dbTable{identifier: quoteIdentifier(name)}
	rows, err := db.Query("SHOW FULL COLUMNS FROM " + table.identifier)
	if err != nil {
		return dbTable{}, err
	}
	defer rows.Close()

	var identifiers []string
	var keyColumns int
	for rows.Next() {
		var col dbColumn
		var sqlType, nullable, key, extra string
		var defaultValue sql.NullString
		var ignored any
		if err := rows.Scan(&col.name, &sqlType, &ignored, &nullable, &key, &defaultValue, &extra, &ignored, &ignored); err != nil {
			return dbTable{}, err
		}
		col.identifier = quoteIdentifier(col.name)
		col.kind = mysqlColumnKind(sqlType)
		col.unsigned = strings.Contains(sqlType, " unsigned")
		col.nullable = nullable == "YES"
		col.hasDefault = defaultValue.Valid
		col.autoIncrement = strings.Contains(extra, "auto_increment")
		col.generated = strings.Contains(extra, "VIRTUAL GENERATED") || strings.Contains(extra, "STORED GENERATED")
		if key == "PRI" {
			table.primaryKey = col
			keyColumns++
		}
		table.columns = append(table.columns, col)
		identifiers = append(identifiers, col.identifier)
	}
	if keyColumns != 1 {
		table.primaryKey = dbColumn{}
	}
	table.selectSQL = "SELECT " + strings.Join(identifiers, ", ") + " FROM " + table.identifier
	return table, rows.Err()
}

func mysqlColumnKind(sqlType string) dbColumnKind {
	if end := strings.IndexAny(sqlType, "( "); end >= 0 {
		sqlType = sqlType[:end]
	}
	switch sqlType {
	case "tinyint", "smallint", "mediumint", "int", "bigint", "year":
		return columnInteger
	case "decimal", "float", "double":
		return columnFloat
	default:
		return columnString
	}
}

func quoteIdentifier(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

func (e *dbExplorer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	response, err := e.route(w, r)
	status := http.StatusOK
	body := dbRecord{"response": response}
	if err != nil {
		status = http.StatusInternalServerError
		message := "internal server error"
		if requestError, ok := err.(dbRequestError); ok {
			status, message = requestError.status, requestError.message
		}
		body = dbRecord{"error": message}
	}
	data, err := json.Marshal(body)
	if err != nil {
		status = http.StatusInternalServerError
		data = []byte(`{"error":"internal server error"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (e *dbExplorer) route(w http.ResponseWriter, r *http.Request) (dbRecord, error) {
	if r.URL.Path == "/" {
		if r.Method == http.MethodGet {
			return dbRecord{"tables": e.tableNames}, nil
		}
		return nil, methodNotAllowed(w, "GET")
	}

	path := strings.TrimSuffix(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	rawName, rawID, hasID := strings.Cut(path, "/")
	name, err := url.PathUnescape(rawName)
	table, ok := e.tables[name]
	if err != nil || !ok {
		return nil, dbRequestError{http.StatusNotFound, "unknown table"}
	}
	if !hasID {
		switch r.Method {
		case http.MethodGet:
			return e.readRecords(r, table, nil)
		case http.MethodPut:
			return e.writeRecord(r, table, nil)
		default:
			return nil, methodNotAllowed(w, "GET, PUT")
		}
	}

	if rawID == "" || strings.Contains(rawID, "/") {
		return nil, dbRequestError{http.StatusNotFound, "record not found"}
	}
	if table.primaryKey.name == "" {
		return nil, fmt.Errorf("table %s requires a single-column primary key", table.identifier)
	}
	decodedID, err := url.PathUnescape(rawID)
	if err != nil {
		return nil, dbRequestError{http.StatusNotFound, "record not found"}
	}
	id, err := table.primaryKey.parseID(decodedID)
	if err != nil {
		return nil, dbRequestError{http.StatusNotFound, "record not found"}
	}
	switch r.Method {
	case http.MethodGet:
		return e.readRecords(r, table, id)
	case http.MethodPost:
		return e.writeRecord(r, table, id)
	case http.MethodDelete:
		result, err := e.db.ExecContext(r.Context(), "DELETE FROM "+table.identifier+table.byID(), id)
		return affectedRows("deleted", result, err)
	default:
		return nil, methodNotAllowed(w, "GET, POST, DELETE")
	}
}

func methodNotAllowed(w http.ResponseWriter, allow string) dbRequestError {
	w.Header().Set("Allow", allow)
	return dbRequestError{http.StatusMethodNotAllowed, "method not allowed"}
}

func (t dbTable) byID() string {
	return " WHERE " + t.primaryKey.identifier + " = ?"
}

func (c dbColumn) parseID(value string) (any, error) {
	switch c.kind {
	case columnInteger:
		if c.unsigned {
			return strconv.ParseUint(value, 10, 64)
		}
		return strconv.ParseInt(value, 10, 64)
	case columnFloat:
		if _, err := strconv.ParseFloat(value, 64); err != nil || !json.Valid([]byte(value)) {
			return nil, fmt.Errorf("invalid numeric identifier")
		}
		return json.Number(value), nil
	default:
		return value, nil
	}
}

func pageNumber(value string, fallback int64) int64 {
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < 0 {
		return fallback
	}
	return number
}

func (e *dbExplorer) readRecords(r *http.Request, table dbTable, id any) (dbRecord, error) {
	query := table.selectSQL
	var args []any
	if id != nil {
		query += table.byID()
		args = []any{id}
	} else {
		if table.primaryKey.name != "" {
			query += " ORDER BY " + table.primaryKey.identifier
		}
		pagination := r.URL.Query()
		query += " LIMIT ? OFFSET ?"
		args = []any{pageNumber(pagination.Get("limit"), 5), pageNumber(pagination.Get("offset"), 0)}
	}
	rows, err := e.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	values := make([]any, len(table.columns))
	destinations := make([]any, len(values))
	for i := range values {
		destinations[i] = &values[i]
	}
	records := make([]dbRecord, 0)
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		record := make(dbRecord, len(table.columns))
		for i, col := range table.columns {
			value := values[i]
			if data, ok := value.([]byte); ok {
				value = string(data)
				if col.kind != columnString {
					value = json.Number(string(data))
				}
			}
			record[col.name] = value
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id == nil {
		return dbRecord{"records": records}, nil
	}
	if len(records) == 0 {
		return nil, dbRequestError{http.StatusNotFound, "record not found"}
	}
	return dbRecord{"record": records[0]}, nil
}

func (e *dbExplorer) writeRecord(r *http.Request, table dbTable, id any) (dbRecord, error) {
	if table.primaryKey.name == "" {
		return nil, fmt.Errorf("table %s requires a single-column primary key", table.identifier)
	}
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	var body dbRecord
	var extra any
	if err := decoder.Decode(&body); err != nil || body == nil || decoder.Decode(&extra) != io.EOF {
		return nil, dbRequestError{http.StatusBadRequest, "invalid JSON body"}
	}

	create := id == nil
	key := table.primaryKey
	if create && !key.autoIncrement && body[key.name] == nil {
		return nil, invalidField(key.name)
	}
	var fields []string
	var args []any
	for _, col := range table.columns {
		if create && (col.autoIncrement || col.generated) {
			continue
		}
		value, exists := body[col.name]
		if !exists {
			if !create || col.nullable || col.hasDefault {
				continue
			}
			// Supply the implicit zero value for required columns under strict SQL mode.
			value = col.zeroValue()
		} else if (!create && (col.name == key.name || col.generated)) || !col.accepts(value) {
			return nil, invalidField(col.name)
		}
		field := col.identifier
		if !create {
			field += " = ?"
		}
		fields = append(fields, field)
		args = append(args, value)
	}
	if create {
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(fields)), ", ")
		query := "INSERT INTO " + table.identifier + " (" + strings.Join(fields, ", ") + ") VALUES (" + placeholders + ")"
		result, err := e.db.ExecContext(r.Context(), query, args...)
		if err != nil {
			return nil, err
		}
		newID := body[key.name]
		if key.autoIncrement {
			lastID, err := result.LastInsertId()
			if err != nil {
				return nil, err
			}
			newID = lastID
			if key.unsigned {
				newID = uint64(lastID)
			}
		}
		return dbRecord{key.name: newID}, nil
	}
	if len(fields) == 0 {
		return dbRecord{"updated": 0}, nil
	}
	query := "UPDATE " + table.identifier + " SET " + strings.Join(fields, ", ") + table.byID()
	result, err := e.db.ExecContext(r.Context(), query, append(args, id)...)
	return affectedRows("updated", result, err)
}

func (c dbColumn) zeroValue() any {
	if c.kind == columnString {
		return ""
	}
	return 0
}

func (c dbColumn) accepts(value any) bool {
	if value == nil {
		return c.nullable
	}
	if c.kind == columnString {
		_, ok := value.(string)
		return ok
	}
	number, ok := value.(json.Number)
	if !ok {
		return false
	}
	_, err := c.parseID(number.String())
	return err == nil
}

func invalidField(name string) dbRequestError {
	return dbRequestError{http.StatusBadRequest, "field " + name + " have invalid type"}
}

func affectedRows(name string, result sql.Result, err error) (dbRecord, error) {
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	return dbRecord{name: count}, err
}

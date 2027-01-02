package main

import (
	"database/sql"
	"flag"
	"fmt"
	"os"
	"time"

	go_ora "github.com/sijms/go-ora/v2"
)

type test2 struct {
	Id    int64           `udt:"test_id"`
	Name  *sql.NullString `udt:"test_name"`
	Data1 string          `udt:"test_data1"`
	Data2 string          `udt:"test_data2"`
	Data3 string          `udt:"test_data3"`
	Date  time.Time       `udt:"test_date"`
}

func createTable(conn *sql.DB) error {
	t := time.Now()
	sqlText := `CREATE TABLE GOORA_TEMP_VISIT(
	VISIT_ID	number(10)	NOT NULL,
	TEST_TYPE   UDTPAR_TYPE,
	PRIMARY KEY(VISIT_ID)
	)`
	_, err := conn.Exec(sqlText)
	if err != nil {
		return err
	}
	fmt.Println("Finish create table GOORA_TEMP_VISIT :", time.Since(t))
	return nil
}

func insertData(conn *sql.DB) error {
	t := time.Now()
	nameText := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const index = 1
	var test test2
	test.Id = int64(index)
	test.Name = &sql.NullString{String: nameText[:index], Valid: true}
	test.Data1 = nameText
	test.Data2 = nameText
	test.Data3 = nameText
	test.Date = time.Now()
	_, err := conn.Exec("INSERT INTO GOORA_TEMP_VISIT(VISIT_ID, TEST_TYPE) VALUES(:1, :2)", index, test)
	if err != nil {
		return err
	}
	fmt.Println("1 row inserted: ", time.Since(t))
	return nil
}

func outputPar(conn *sql.DB) error {
	t := time.Now()
	sqlText := `BEGIN 
SELECT VISIT_ID, TEST_TYPE INTO :1, :2 FROM GOORA_TEMP_VISIT WHERE VISIT_ID = 1;
END;`
	var (
		visitId int64
		test    test2
	)
	_, err := conn.Exec(sqlText, go_ora.Out{Dest: &visitId}, go_ora.Out{Dest: &test})
	if err != nil {
		return err
	}
	fmt.Println("ID: ", visitId)
	fmt.Println("Test: ", test)
	fmt.Println("Test Name: ", test.Name)
	fmt.Println("Finish query output par: ", time.Since(t))
	return nil
}
func queryData(conn *sql.DB) (err error) {
	t := time.Now()
	rows, err := conn.Query("SELECT VISIT_ID, TEST_TYPE FROM GOORA_TEMP_VISIT")
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
	}()
	var (
		visitID int64
		test    test2
		count   int
	)
	for rows.Next() {
		err = rows.Scan(&visitID, &test)
		if err != nil {
			return err
		}
		fmt.Println("ID: ", visitID)
		fmt.Println("Name: ", test.Name)
		fmt.Println("Data1: ", test.Data1)
		fmt.Println("Data2: ", test.Data2)
		fmt.Println("Data3: ", test.Data3)
		fmt.Println("Time: ", test.Date)
		count++
	}
	if rows.Err() != nil {
		return rows.Err()
	}
	fmt.Printf("Finish query %d rows: %v\n", count, time.Since(t))
	return nil
}

func dropTable(conn *sql.DB) error {
	t := time.Now()
	_, err := conn.Exec("drop table GOORA_TEMP_VISIT purge")
	if err != nil {
		return err
	}
	fmt.Println("Finish drop table: ", time.Since(t))
	return nil
}

func createUDT(conn *sql.DB) error {
	t := time.Now()
	sqlText := `create or replace TYPE UDTPAR_TYPE IS OBJECT 
(
    TEST_ID NUMBER(10, 0),
    TEST_NAME VARCHAR2(200),
	TEST_DATA1 CLOB,
	TEST_DATA2 VARCHAR2(200),
	TEST_DATA3 VARCHAR2(200),
	TEST_DATE DATE
)`
	_, err := conn.Exec(sqlText)
	if err != nil {
		return err
	}
	fmt.Println("Finish create UDT: ", time.Since(t))
	return nil
}

func dropUDT(conn *sql.DB) error {
	t := time.Now()
	_, err := conn.Exec("drop type UDTPAR_TYPE")
	if err != nil {
		return err
	}
	fmt.Println("Finish drop UDT: ", time.Since(t))
	return nil
}

func usage() {
	fmt.Println()
	fmt.Println("udt_par")
	fmt.Println("  a complete code for testing user define type (UDT) parameter [input and output].")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println(`  udt_par -server server_url`)
	flag.PrintDefaults()
	fmt.Println()
	fmt.Println("Example:")
	fmt.Println(`  udt_par -server "oracle://user:pass@server/service_name"`)
	fmt.Println()
}

func main() {
	var (
		server string
	)
	flag.StringVar(&server, "server", "", "Server's URL, oracle://user:pass@server/service_name")
	flag.Parse()
	connStr := os.ExpandEnv(server)
	if connStr == "" {
		connStr = os.Getenv("DSN")
	}
	if connStr == "" {
		fmt.Println("Missing -server option")
		usage()
		os.Exit(1)
	}
	conn, err := sql.Open("oracle", connStr)
	if err != nil {
		fmt.Println("Can't open connection", err)
		return
	}

	defer func() {
		err = conn.Close()
		if err != nil {
			fmt.Println("Can't close connection", err)
		}
	}()
	err = createUDT(conn)
	if err != nil {
		fmt.Println("Can't create UDT: ", err)
		return
	}
	defer func() {
		err = dropUDT(conn)
		if err != nil {
			fmt.Println("Can't drop UDT", err)
		}
	}()
	err = createTable(conn)
	if err != nil {
		fmt.Println("Can't create table: ", err)
		return
	}
	defer func() {
		err = dropTable(conn)
		if err != nil {
			fmt.Println("Can't drop table: ", err)
		}
	}()
	err = go_ora.RegisterType(conn, "UDTPAR_TYPE", "", test2{})
	if err != nil {
		fmt.Println("Can't register UDT: ", err)
		return
	}
	fmt.Println("UDT registered successfully")

	err = insertData(conn)
	if err != nil {
		fmt.Println("Can't insert data: ", err)
		return
	}
	err = queryData(conn)
	if err != nil {
		fmt.Println("Can't query data: ", err)
		return
	}
	err = outputPar(conn)
	if err != nil {
		fmt.Println("Can't query output par: ", err)
		return
	}

}

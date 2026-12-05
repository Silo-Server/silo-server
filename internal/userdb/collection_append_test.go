package userdb

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

func TestSQLiteCollectionAppend(t *testing.T) {
	storetest.RunCollectionAppend(t, newConformanceStore(t))
}

func TestSQLiteCollectionSortPreferenceList(t *testing.T) {
	storetest.RunCollectionSortPreferenceList(t, newConformanceStore(t))
}

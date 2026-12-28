package httpapi

import (
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"net/url"
	"testing"
)

func TestM4JellyfinPeopleFieldsAndPersonDetail(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSeedPersons(t, app)
	now := "2026-01-01 00:00:00.000000"
	// Add a cast credit to the tv series so series/episode People can be checked too.
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 4, 2, 1, 'cast', 'Host', 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	token, _ := jfTestAuth(t, app, "people-fields-device")
	movieGUID := jfGUID(jfKindItem, 1, 0, 0)
	seriesGUID := jfGUID(jfKindItem, 2, 0, 0)
	seasonGUID := jfGUID(jfKindSeason, 2, 1, 0)
	episodeGUID := jfGUID(jfKindEpisode, 2, 1, 1)

	detail := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+movieGUID+"?ApiKey="+token, "", nil))
	people, ok := detail["People"].([]any)
	if !ok || len(people) != 3 {
		t.Fatalf("movie People=%v", detail["People"])
	}
	leo := people[0].(map[string]any)
	wantTag := md5.Sum([]byte("/p1.jpg"))
	if leo["Name"] != "莱昂纳多·迪卡普里奥" || leo["Id"] != jfGUID(jfKindPerson, 1, 0, 0) ||
		leo["Type"] != "Actor" || leo["Role"] != "Dom Cobb" || leo["PrimaryImageTag"] != hex.EncodeToString(wantTag[:]) {
		t.Fatalf("leo person=%s", jsonString(leo))
	}
	joseph := people[1].(map[string]any)
	if joseph["Name"] != "约瑟夫·高登-莱维特" || joseph["Type"] != "Actor" || joseph["Role"] != "Arthur" {
		t.Fatalf("joseph person=%s", jsonString(joseph))
	}
	nolan := people[2].(map[string]any)
	if nolan["Name"] != "克里斯托弗·诺兰" || nolan["Type"] != "Director" || nolan["Role"] != nil {
		t.Fatalf("nolan person=%s", jsonString(nolan))
	}

	// Series and episode carry People; Season does not.
	series := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+seriesGUID+"?ApiKey="+token, "", nil))
	seriesPeople, ok := series["People"].([]any)
	if !ok || len(seriesPeople) != 1 || seriesPeople[0].(map[string]any)["Role"] != "Host" {
		t.Fatalf("series People=%v", series["People"])
	}
	episode := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+episodeGUID+"?ApiKey="+token, "", nil))
	if ep, ok := episode["People"].([]any); !ok || len(ep) != 1 {
		t.Fatalf("episode People=%v", episode["People"])
	}
	season := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+seasonGUID+"?ApiKey="+token, "", nil))
	if _, ok := season["People"]; ok {
		t.Fatalf("season should not have People: %s", jsonString(season))
	}

	// List endpoints gate People behind fields=People.
	plain := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ids="+movieGUID, "", nil))
	plainItem := plain["Items"].([]any)[0].(map[string]any)
	if _, ok := plainItem["People"]; ok {
		t.Fatalf("plain list item has People: %s", jsonString(plainItem))
	}
	gated := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ids="+movieGUID+"&fields=People", "", nil))
	gatedItem := gated["Items"].([]any)[0].(map[string]any)
	if gp, ok := gatedItem["People"].([]any); !ok || len(gp) != 3 {
		t.Fatalf("gated list People=%v", gatedItem["People"])
	}

	// Person GUID resolves to the Person DTO instead of 404.
	personGUID := jfGUID(jfKindPerson, 1, 0, 0)
	personRec := doRequest(t, app, http.MethodGet, "/Items/"+personGUID+"?ApiKey="+token, "", nil)
	if personRec.Code != http.StatusOK {
		t.Fatalf("person detail status=%d body=%s", personRec.Code, personRec.Body.String())
	}
	person := decodeJSON(t, personRec)
	if person["Type"] != "Person" || person["Name"] != "莱昂纳多·迪卡普里奥" ||
		person["OriginalTitle"] != "Leonardo DiCaprio" || person["Id"] != personGUID ||
		person["ImageTags"].(map[string]any)["Primary"] != hex.EncodeToString(wantTag[:]) {
		t.Fatalf("person detail=%s", jsonString(person))
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+jfGUID(jfKindPerson, 999, 0, 0)+"?ApiKey="+token, "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing person status=%d", rec.Code)
	}

	// personIds filter keeps working alongside People output.
	byPerson := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&personIds="+url.QueryEscape(personGUID)+"&fields=People", "", nil))
	items := byPerson["Items"].([]any)
	if len(items) != 2 {
		t.Fatalf("personIds items=%s", jsonString(items))
	}
}
